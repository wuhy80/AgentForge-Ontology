package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type dataRoutingSend func(*dataProcessLoadStats, *publicSecurityHTTP, int, string, string, string, any, map[string]string, int, any) error

// Compare two reads during the SAME deliberately blocked create. The
// uncommitted key is local to this disposable fixture and always rolled back.
// This reproduces an occupied slot, not a particular storage or commit delay.
func verifyDataRoutingWait(t *testing.T, ctx context.Context, db *sql.DB, f *dataProcessFixture, subject string, replicas, busy int, spec c.QuerySpec, send dataRoutingSend) {
	t.Helper()
	if subject == "" {
		t.Fatal("missing routing fixture subject")
	}
	key := c.NewID()
	base := "/data/schemas/" + f.model.Definition.ID + "/instances"
	input := c.WriteRequest{IdempotencyKey: key, Values: map[string]json.RawMessage{
		f.name: raw("temporary-" + key), f.area: raw("temporary"), f.amount: raw(dataProcessSeedAmount),
	}}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal("open routing fixture lock")
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO af_data_idempotency
 (tenant_id,schema_id,subject_id,request_key,request_hash,entity_id,response)
 VALUES (?,?,?,?,'','','pending:routing-fixture')`, f.tenant, f.model.Definition.ID, subject, key); err != nil {
		t.Fatal("reserve routing fixture key")
	}
	// Observe the actual waiter for this connection before sending reads.
	var connection uint64
	if err = tx.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&connection); err != nil {
		t.Fatal("cannot identify fixture connection")
	}
	router := newDataLoadRouter(replicas)
	stats := &dataProcessLoadStats{httpLatency: map[string][]time.Duration{}}
	stats.waits.origin = time.Now()
	defer stats.waits.pending.Wait()
	var row c.Instance
	start := time.Now()
	create := make(chan error, 1)
	process, release := router.reserve(&dataLoadRoute{first: -1}, busy)
	go func() {
		defer close(create)
		defer release()
		create <- send(stats, f.admin, process, "create", "POST", base, input, nil, 201, &row)
	}()
	defer func() {
		_ = tx.Rollback()
		for range create {
		}
	}()
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		var blocked bool
		// InnoDB may materialize an implicit insert lock in the waiting
		// thread. Match the owning transaction rather than the instrumenting
		// thread, whose identifier may be missing for the blocker.
		err = db.QueryRowContext(wait, `SELECT EXISTS(
 SELECT 1 FROM performance_schema.data_lock_waits w
 JOIN performance_schema.data_locks l ON l.ENGINE=w.ENGINE AND l.ENGINE_LOCK_ID=w.REQUESTING_ENGINE_LOCK_ID
 JOIN information_schema.innodb_trx t ON t.trx_id=w.BLOCKING_ENGINE_TRANSACTION_ID
 WHERE t.trx_mysql_thread_id=? AND l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME='af_data_idempotency')`, connection).Scan(&blocked)
		if err != nil {
			t.Fatal("cannot verify blocked create")
		}
		if blocked {
			break
		}
		select {
		case <-wait.Done():
			t.Fatal("create did not queue for the reserved key")
		case <-create:
			t.Fatal("create completed before contention probe")
		case <-time.After(5 * time.Millisecond):
		}
	}
	observed := time.Now()
	alternate, finish := router.reserve(&dataLoadRoute{first: -1}, busy)
	if alternate == busy {
		t.Fatal("router selected the occupied process")
	}
	var rejected c.Error
	var accepted c.QueryResult
	// Both requests are independent. Never retry a failed read on a peer.
	fixed := make(chan error, 1)
	go func() {
		fixed <- send(stats, f.reader, busy, "fixed", "POST", "/data/query", spec, nil, 429, &rejected)
	}()
	readErr := send(stats, f.reader, alternate, "alternate", "POST", "/data/query", spec, nil, 200, &accepted)
	finish()
	fixedErr := <-fixed
	if fixedErr != nil || rejected.Code != "data_busy" || readErr != nil ||
		checkDataProcessSeedPage(f, accepted, 0, 2, spec.Page.Limit, true) != nil {
		t.Fatalf("routing wait comparison failed: fixed=%v alternate=%v", fixedErr, readErr)
	}
	// Keep the known wait for at least 750ms, even on fast hosts.
	if left := 750*time.Millisecond - time.Since(observed); left > 0 {
		time.Sleep(left)
	}
	held := time.Since(observed)
	if err = tx.Rollback(); err != nil {
		t.Fatal("release routing fixture key")
	}
	if err = <-create; err != nil {
		t.Fatalf("create after rollback: %v", err)
	}
	<-create // wait for the reservation to be released
	createMS := time.Since(start).Milliseconds()
	if row.ID == "" || row.ETag == "" || stats.limited != 1 || router.diverted != 1 || router.contended != 0 {
		t.Fatal("unexpected contention outcome")
	}
	router.report(t, busy+1, "controlled", 2)
	// Verify the actual committed identity and the recovered process, then
	// remove only the synthetic row through the same public HTTP interface.
	var replay c.Instance
	if err = send(stats, f.admin, alternate, "replay", "POST", base, input, nil, 200, &replay); err != nil || replay.ID != row.ID || replay.ETag != row.ETag {
		t.Fatal("committed create was not replayable on another process")
	}
	if err = send(stats, f.admin, busy, "delete", "DELETE", base+"/"+row.ID, nil, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 204, nil); err != nil {
		t.Fatal("recovered process did not delete fixture row")
	}
	t.Logf("data_process_controlled_wait busy=%d alternate=%d held_ms=%d create_ms=%d fixed_429_ms=%d alternate_200_ms=%d replay=true cleanup=true",
		busy, alternate, held.Milliseconds(), createMS, stats.httpLatency["fixed"][0].Milliseconds(), stats.httpLatency["alternate"][0].Milliseconds())
}
