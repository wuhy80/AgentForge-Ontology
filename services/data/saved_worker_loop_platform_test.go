package data

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedSnapshotWorker(t *testing.T) {
	testManagedSnapshotWorker(t, "mysql")
}

func TestPostgreSQLManagedSnapshotWorker(t *testing.T) {
	testManagedSnapshotWorker(t, "postgresql")
}

func testManagedSnapshotWorker(t *testing.T, driver string) {
	// The production loop claims and purges across all tenants. A regular
	// integration DSN alone must never opt a database into this test.
	if os.Getenv("DATA_TEST_SNAPSHOT_WORKER") != "1" {
		t.Skip("requires DATA_TEST_SNAPSHOT_WORKER=1 and a dedicated disposable database")
	}
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_READ_TEST_DSN")
	db := engine.DB()
	var occupied bool
	if err := db.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM af_data_saved_query_snapshots)").Scan(&occupied); err != nil || occupied {
		t.Fatal("refusing to start the global worker without an empty snapshot queue")
	}

	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	createManagedReadTable(t, engine, d)
	f := newManagedSavedReaders(t, engine, d, testFieldDept)
	rows := managedReadFixture{engine: engine, d: d}
	insert := func(tenant, code, dept string) c.Instance {
		t.Helper()
		id := c.NewID()
		etag := rows.insert(t, tenant, id, map[string]any{testFieldCode: code, testFieldDept: dept})
		return c.Instance{ID: id, SchemaID: d.ID, ETag: etag, Values: map[string]json.RawMessage{testFieldCode: raw(code)}}
	}
	first := insert(d.TenantID, "B", "组内")
	private := insert(d.TenantID, "C", "个人")
	insert(c.NewID(), "D", "组内")
	saved := f.owner.create(c.SavedQueryInput{
		Name: "后台订阅", Source: c.SavedQuerySource{Kind: "visual"},
		Query: c.QuerySpec{
			From: c.Source{SchemaID: d.ID}, Select: []string{testFieldCode}, Page: c.Page{Limit: 10},
			OrderBy: []c.Order{{Field: testFieldCode, Direction: "asc"}},
		},
	})
	path := "/" + saved.ID
	f.owner.check("PUT", path+"/sharing", strconv.Quote(saved.ETag), c.SavedQuerySharing{GroupID: f.groupID}, 204, nil)
	shared := f.subscriber.get(saved.ID)
	if !shared.Shared || shared.GroupID != f.groupID {
		t.Fatal("subscriber did not receive the group template")
	}
	snapshot := path + "/snapshot"
	var initial c.SavedQuerySnapshot
	f.subscriber.check("POST", snapshot, strconv.Quote(shared.ETag), c.SavedQuerySnapshotInput{IntervalMinutes: 1}, 201, &initial)
	if initial.ID == "" || initial.Failed || initial.ResultRevision != 1 {
		t.Fatal("missing initial subscription revision")
	}
	checkRows := func(want ...c.Instance) {
		t.Helper()
		var got c.QueryResult
		f.subscriber.check("GET", snapshot+"/result", "", nil, 200, &got)
		if got.HasMore || len(got.Fields) != 1 || got.Fields[0].ID != testFieldCode || !reflect.DeepEqual(got.Data, want) {
			t.Fatal("snapshot did not match the subscriber's visible rows and projection")
		}
	}
	checkRows(first)
	added := insert(d.TenantID, "A", "组内")

	// Observe only the worker's authorization calls, independently of HTTP
	// rechecks. The fixture resolves the subscriber's original session by fingerprint.
	cfg := f.worker.cfg
	var granted, denied atomic.Bool
	cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		decision, err := f.worker.cfg.Authorizer.Authorize(ctx, p, req)
		if err == nil && p.TenantID == d.TenantID && p.Subject == f.subscriberID && req.ResourceID == d.ID && req.Operation == "instance.query" {
			if decision.Allow {
				granted.Store(true)
			} else {
				denied.Store(true)
			}
		}
		return decision, err
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunSavedSnapshotWorker(ctx, cfg)
	}()
	// Join before fixture cleanup, including when an assertion fails.
	defer func() {
		select {
		case <-done:
			t.Error("snapshot worker stopped before cancellation")
		default:
		}
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("snapshot worker did not stop promptly on cancellation")
		}
	}()

	// Advance only our subscription's due time. Wait for the committed state
	// without invoking the refresh implementation or assuming a particular tick.
	refresh := func(removed bool) {
		t.Helper()
		wait, stop := context.WithTimeout(ctx, 12*time.Second)
		defer stop()
		schedule := "UPDATE af_data_saved_query_snapshots SET due_at=" + f.worker.platformNow() +
			" WHERE " + snapshotKey + " AND config_id=? AND fingerprint=? AND lease_id IS NULL"
		res, err := db.ExecContext(wait, f.worker.platformBind(schedule), d.TenantID, f.subscriberID, saved.ID, initial.ID, sessionFingerprint(f.subscriber.token))
		if err != nil {
			t.Fatalf("schedule subscriber refresh: %T", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatal("expected to schedule exactly one subscriber session")
		}
		row := "SELECT 1 FROM af_data_saved_query_snapshots WHERE " + snapshotKey
		query := "SELECT NOT EXISTS(" + row + ")"
		args := []any{d.TenantID, f.subscriberID, saved.ID}
		if !removed {
			query = "SELECT EXISTS(" + row + " AND config_id=? AND result_revision=? AND NOT failed AND lease_id IS NULL AND due_at>checked_at)"
			args = append(args, initial.ID, initial.ResultRevision+1)
		}
		query = f.worker.platformBind(query)
		poll := time.NewTicker(100 * time.Millisecond)
		defer poll.Stop()
		for {
			select {
			case <-done:
				t.Fatal("snapshot worker exited while the subscription was due")
			case <-wait.Done():
				t.Fatalf("timed out waiting for snapshot worker (removal=%t)", removed)
			case <-poll.C:
				var ready bool
				if err := db.QueryRowContext(wait, query, args...).Scan(&ready); err != nil {
					t.Fatalf("poll snapshot queue: %T", err)
				}
				if ready {
					return
				}
			}
		}
	}
	refresh(false)
	var updated c.SavedQuerySnapshot
	f.subscriber.check("GET", snapshot, "", nil, 200, &updated)
	if !granted.Load() || updated.ID != initial.ID || updated.Failed || updated.ResultRevision != initial.ResultRevision+1 {
		t.Fatal("worker did not publish the next revision as the original subscriber")
	}
	checkRows(added, first)
	f.owner.check("GET", snapshot+"/result", "", nil, 404, nil)

	f.revoked.Store(true)
	refresh(true)
	if !denied.Load() {
		t.Fatal("subscription disappeared without a worker authorization denial")
	}
	var remaining *c.SavedQuerySnapshot
	f.subscriber.check("GET", snapshot, "", nil, 200, &remaining)
	if remaining != nil {
		t.Fatal("revoked subscription is still visible")
	}
	f.subscriber.check("GET", snapshot+"/result", "", nil, 404, nil)
	var owned c.QueryResult
	f.owner.check("POST", path+"/execute", "", c.SavedQueryExecuteRequest{}, 200, &owned)
	if !reflect.DeepEqual(owned.Data, []c.Instance{added, first, private}) {
		t.Fatal("subscriber revocation affected the owner's query or row visibility")
	}
}
