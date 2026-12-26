package data

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLManagedSchemaLifecycle(t *testing.T) {
	const lifecycle = "managed-storage-lifecycle"
	const deletion = "managed-storage-delete-check"
	const recovery = "managed-storage-recovery"
	f := newPlatformMutationFixture(t, "postgresql")
	ctx, db := t.Context(), f.engine.DB()
	tenant, id, owner := f.p.TenantID, f.current.Definition.ID, f.p.Subject
	foreign, other := c.NewID(), c.NewID()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_saved_queries", "af_data_csv_imports", "af_data_outbox",
			"af_data_property_files", "af_data_record_comments", "af_data_comment_reply_reads",
			"af_data_record_follows", "af_data_write_receipts"} {
			if _, err := db.ExecContext(cleanup, "DELETE FROM "+table+" WHERE tenant_id IN ($1,$2)", tenant, foreign); err != nil {
				t.Errorf("clean up %s: %v", table, err)
			}
		}
	})
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	gate := func(want string) {
		t.Helper()
		var status, digest string
		err := db.QueryRowContext(ctx, "SELECT status,digest FROM af_data_gates WHERE tenant_id=$1 AND definition_id=$2", tenant, id).Scan(&status, &digest)
		if err != nil || status != want || digest != f.current.ETag {
			t.Fatalf("expected unchanged digest and %s gate, got %q: %v", want, status, err)
		}
	}
	impact := func(route string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, "GET", "/internal/definitions/"+id+"/"+route, nil)
		r.Header.Set("Authorization", "Bearer "+f.core.cfg.ServiceToken)
		r.Header.Set("X-Tenant-ID", tenant)
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: HTTP %d, want %d and no-store", route, w.Code, want)
		}
		return w
	}
	blocked := func(route, code string) {
		t.Helper()
		for _, preview := range []bool{true, false} {
			w := f.schemaLifecycle(route, false, preview, 409)
			if got := mutationDecode[c.Error](t, w).Code; got != code {
				t.Fatalf("%s preview=%t: got %q, want %q", route, preview, got, code)
			}
		}
	}

	if mutationDecode[c.StorageDefinitionImpact](t, impact("storage-impact", 200)).HasData {
		t.Fatal("new managed table reported stored instances")
	}
	blocked(deletion, "mapping_unavailable")
	if w := f.schemaLifecycle(lifecycle, false, true, 204); w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("lifecycle preview must not be cached")
	}
	gate("ready")

	query := c.QuerySpec{From: c.Source{SchemaID: id}}
	checkPGSchemaWriter(f, "definition_saved_query_in_use", func(tx *sql.Tx) error {
		r := httptest.NewRequestWithContext(ctx, "POST", "/data/saved-queries", nil)
		if err := f.core.lockSavedQueryDefinitions(r, tx, tenant, query); err != nil {
			return err
		}
		template := string(mustMutationJSON(t, c.SavedQueryInput{Query: query}))
		_, err := tx.ExecContext(ctx, `INSERT INTO af_data_saved_queries
			(tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at)
			VALUES ($1,$2,$3,'saved',$4,$5,$6,now(),now())`, tenant, owner, c.NewID(), []byte("saved"), template, f.current.ETag)
		return err
	})
	if !mutationDecode[c.SavedQueryDefinitionImpact](t, impact("saved-query-impact", 200)).Referenced {
		t.Fatal("saved query reference missing from impact")
	}
	blocked(lifecycle, "definition_saved_query_in_use")
	exec("DELETE FROM af_data_saved_queries WHERE tenant_id=$1", tenant)
	unrelated := c.SavedQueryInput{Query: c.QuerySpec{From: c.Source{SchemaID: other}}}
	exec(`INSERT INTO af_data_saved_queries
		(tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at)
		SELECT $1,$2,gen_random_uuid()::text,'budget-'||n,convert_to('budget-'||n,'UTF8'),$3,$4,now(),now()
		FROM generate_series(1,$5::int) AS seq(n)`,
		tenant, owner, string(mustMutationJSON(t, unrelated)), f.current.ETag, savedQueryImpactBudget+1)
	for _, preview := range []bool{true, false} {
		w := f.schemaLifecycle(lifecycle, false, preview, 422)
		if mutationDecode[c.Error](t, w).Code != "saved_query_impact_budget" {
			t.Fatalf("unexpected saved query budget error, preview=%t", preview)
		}
	}
	gate("ready")
	exec("DELETE FROM af_data_saved_queries WHERE tenant_id=$1", tenant)

	// The first chunk targets a mapped source. Only the second names this managed Schema.
	job := c.NewID()
	plan := csvTargetPlan{Chunks: []csvChunkTarget{
		{SchemaID: other, ETag: digest(other), Mapped: &mappedCSVTarget{SourceID: c.NewID(), Identity: digest(job)}},
		{SchemaID: id, ETag: f.current.ETag},
	}}
	checkPGSchemaWriter(f, "definition_csv_import_in_use", func(tx *sql.Tx) error {
		if err := f.core.gate(ctx, tx, f.p, f.current); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO af_data_csv_imports
			(tenant_id,subject_id,id,schema_id,schema_etag,request_hash,fingerprint,total_chunks,expires_at,mapped_target)
			VALUES ($1,$2,$3,$4,$5,'','',2,now()+interval '1 hour',$6)`,
			tenant, owner, job, other, plan.Chunks[0].ETag, string(mustMutationJSON(t, plan)))
		return err
	})
	const matchJob = " WHERE tenant_id=$1 AND subject_id=$2 AND id=$3"
	for _, state := range []string{"queued", "failed", "paused", "pausing"} {
		exec("UPDATE af_data_csv_imports SET status=$4"+matchJob, tenant, owner, job, state)
		blocked(lifecycle, "definition_csv_import_in_use")
	}
	exec("UPDATE af_data_csv_imports SET status='queued',expires_at=now()-interval '1 hour'"+matchJob, tenant, owner, job)
	f.schemaLifecycle(lifecycle, false, true, 204)
	// Expiry alone cannot clear a possible source commit.
	exec("UPDATE af_data_csv_imports SET mapped_pending=$4"+matchJob, tenant, owner, job, digest(job))
	blocked(lifecycle, "definition_csv_import_in_use")
	exec("UPDATE af_data_csv_imports SET status='canceling'"+matchJob, tenant, owner, job)
	blocked(lifecycle, "definition_csv_import_in_use")
	// A plan unreadable as jsonb must not silently hide the model it uses.
	for _, damaged := range []string{`{"chunks":[1e200000]}`, `{"chunks":["\u0000"]}`} {
		exec("UPDATE af_data_csv_imports SET mapped_target=$4"+matchJob, tenant, owner, job, damaged)
		blocked(lifecycle, "definition_csv_import_in_use")
	}
	plan.Chunks[1].SchemaID = c.NewID()
	exec("UPDATE af_data_csv_imports SET mapped_target=$4"+matchJob, tenant, owner, job, string(mustMutationJSON(t, plan)))
	f.schemaLifecycle(lifecycle, false, true, 204)
	gate("ready")
	plan.Chunks[1].SchemaID = id
	exec("UPDATE af_data_csv_imports SET status='canceled',mapped_pending='',mapped_target=$4"+matchJob,
		tenant, owner, job, string(mustMutationJSON(t, plan)))

	run := c.NewID()
	checkPGSchemaWriter(f, "definition_stage_compute_in_use", func(tx *sql.Tx) error {
		if err := f.core.gate(ctx, tx, f.p, f.current); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload)
			VALUES ($1,$2,$3,$4,'record.lifecycle.transitioned','{}')`, run, tenant, id, c.NewID()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO af_data_lifecycle_computations (id,fingerprint,expires_at,status)
			VALUES ($1,'',now()-interval '1 hour','pending')`, run)
		return err
	})
	blocked(lifecycle, "definition_stage_compute_in_use")
	const setState = "UPDATE af_data_lifecycle_computations SET status=$2 WHERE id=$1"
	exec(setState, run, "succeeded")
	f.schemaLifecycle(lifecycle, false, false, 204)
	gate("lifecycle_paused")
	if mutationDecode[c.Error](t, impact("storage-impact", 409)).Code != "mapping_unavailable" {
		t.Fatal("paused storage must not report an empty table")
	}
	write := f.call("POST", "/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: mutationValues("blocked")}, "", 409)
	if mutationDecode[c.Error](t, write).Code != "mapping_unavailable" {
		t.Fatal("write was not rejected by the paused gate")
	}

	// Deletion must recheck work retained by previously paused definitions.
	for _, state := range []string{"pending", "queued", "running", "unknown"} {
		exec(setState, run, state)
		blocked(deletion, "definition_stage_compute_in_use")
	}
	for _, state := range []string{"succeeded", "failed", "canceled", "interrupted", "timed_out"} {
		exec(setState, run, state)
		f.schemaLifecycle(deletion, false, false, 204)
	}
	exec(setState, run, "running")
	for _, scope := range [][2]string{{tenant, other}, {foreign, id}} {
		exec("UPDATE af_data_outbox SET tenant_id=$2,schema_id=$3 WHERE id=$1", run, scope[0], scope[1])
		f.schemaLifecycle(deletion, false, false, 204)
	}
	exec("UPDATE af_data_csv_imports SET status='canceling',mapped_pending=$4"+matchJob, tenant, owner, job, digest(job))
	blocked(deletion, "definition_csv_import_in_use")
	exec(`UPDATE af_data_csv_imports SET status='queued',mapped_pending='',mapped_target=NULL,
		schema_id=$4,schema_etag=$5,total_chunks=1,expires_at=now()+interval '1 hour'`+matchJob, tenant, owner, job, id, f.current.ETag)
	blocked(deletion, "definition_csv_import_in_use")
	exec("UPDATE af_data_csv_imports SET tenant_id=$4"+matchJob, tenant, owner, job, foreign)

	for _, seed := range []struct {
		table, columns, values string
	}{
		{"af_data_property_files", "field_id,content", "$4,'attachment'"},
		{"af_data_record_comments", "id,author,parent_id,body,created_at,etag", "$4,'author','','comment',now(),$4"},
		{"af_data_comment_reply_reads", "reply_id,subject_id", "$4,'reader'"},
		{"af_data_record_follows", "subject_id", "$4"},
		{"af_data_record_notices", "id,subject_id,created_at", "$4,'reader',now()"},
		{"af_data_record_approvals", "id,assignee,submitted_by,submitted_at,state,note", "$4,'reviewer','author',now(),'pending',''"},
		{"af_data_record_lifecycles", "stage_id,updated_at,updated_by", "$4,now(),'author'"},
		{"af_data_record_lifecycle_runs", "id,transition_id,from_stage_id,to_stage_id,actor,note,created_at", "$4,$4,$4,$4,'author','',now()"},
	} {
		exec("INSERT INTO "+seed.table+" (tenant_id,schema_id,entity_id,"+seed.columns+") VALUES ($1,$2,$3,"+seed.values+")",
			tenant, id, c.NewID(), c.NewID())
		blocked(deletion, "definition_retained_records")
		exec("DELETE FROM "+seed.table+" WHERE tenant_id=$1 AND schema_id=$2", tenant, id)
	}
	exec("INSERT INTO af_data_record_follows (tenant_id,schema_id,entity_id,subject_id) VALUES ($1,$2,$3,$4)", foreign, id, c.NewID(), owner)
	for _, preview := range []bool{true, false} {
		f.schemaLifecycle(deletion, false, preview, 204)
	}
	if w := f.schemaLifecycle(recovery, true, true, 204); w.Header().Get("X-Ontology-Storage-Status") != "lifecycle_paused" {
		t.Fatal("restore preview did not report the paused gate")
	}
	gate("lifecycle_paused")
	f.schemaLifecycle(lifecycle, true, false, 204)
	gate("ready")

	table := "public." + pgManagedIdent(tableName(id))
	exec("ALTER TABLE " + table + " ADD COLUMN lifecycle_drift INT")
	blocked(lifecycle, "mapping_unavailable")
	exec("ALTER TABLE " + table + " DROP COLUMN lifecycle_drift")
	func() {
		detached := pgManagedIdent(tableName(id) + "_detached")
		exec("ALTER TABLE " + table + " RENAME TO " + detached)
		defer exec("ALTER TABLE public." + detached + " RENAME TO " + pgManagedIdent(tableName(id)))
		blocked(lifecycle, "mapping_unavailable")
		for _, preview := range []bool{true, false} {
			w := f.schemaLifecycle(lifecycle, true, preview, 409)
			if mutationDecode[c.Error](t, w).Code != "mapping_unavailable" {
				t.Fatalf("restore missed absent physical table, preview=%t", preview)
			}
		}
	}()
	gate("ready")
	f.create("restored")
	if !mutationDecode[c.StorageDefinitionImpact](t, impact("storage-impact", 200)).HasData {
		t.Fatal("restored storage did not report the new instance")
	}
	blocked(lifecycle, "definition_data_in_use")
	gate("ready")
}

// A preview reads committed state. Final disable must wait on the writer's
// gate and see its new dependency after commit, even if the transaction began earlier.
func checkPGSchemaWriter(f *mutationFixture, code string, seed func(*sql.Tx) error) {
	t := f.t
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := f.engine.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := seed(tx); err != nil {
		t.Fatal(err)
	}
	const lifecycle = "managed-storage-lifecycle"
	f.schemaLifecycle(lifecycle, false, true, 204)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.schemaLifecycle(lifecycle, false, false, 409) }()
	// Observe the actual lock conflict instead of assuming the request started
	// within a fixed sleep on a busy test host.
	const waiting = `SELECT EXISTS (
		SELECT FROM pg_catalog.pg_locks held JOIN pg_catalog.pg_locks waiter USING (transactionid)
		WHERE held.pid=pg_backend_pid() AND held.granted AND NOT waiter.granted)`
	for {
		var blocked bool
		if err := tx.QueryRowContext(ctx, waiting).Scan(&blocked); err != nil {
			t.Fatalf("wait for %s gate conflict: %v", code, err)
		}
		if blocked {
			break
		}
		select {
		case w := <-done:
			t.Fatalf("disable bypassed %s writer: HTTP %d", code, w.Code)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case w := <-done:
		if got := mutationDecode[c.Error](t, w).Code; got != code {
			t.Fatalf("disable after writer commit: got %q, want %q", got, code)
		}
	case <-ctx.Done():
		t.Fatalf("disable did not resume after %s writer committed", code)
	}
}
