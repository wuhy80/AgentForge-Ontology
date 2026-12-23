package data

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func TestMySQLLifecycleRoutingGuards(t *testing.T) {
	routeGuardTests(t, "mysql")
}

func TestPostgreSQLLifecycleRoutingGuards(t *testing.T) {
	routeGuardTests(t, "postgresql")
}

func routeGuardTests(t *testing.T, driver string) {
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_MANAGED_TEST_DSN")

	// The actor first reads the target, then authorizes and rechecks each
	// branch query. Restrict only the second hop, after the first has matched.
	hidden := allowed()
	hidden.ReadFields = []string{testFieldCode, testFieldDept}
	filtered := allowed()
	filtered.ReadFields = []string{"*"}
	filtered.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D2")}
	for _, tc := range []struct {
		name, operation string
		check           int
		decision        c.Decision
		status          int
		code            string
	}{
		{"LaterBranchUnreadable", "instance.read", 4, hidden, 403, "forbidden_field"},
		{"ReadRowFilter", "instance.read", 4, filtered, 404, "not_found"},
		{"ReadRevoked", "instance.read", 5, c.Decision{}, 403, "forbidden"},
		{"ReadFieldsChanged", "instance.read", 5, hidden, 409, "authorization_changed"},
		{"PatchRevokedAfterWrites", "instance.patch", 2, c.Decision{}, 403, "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := routeGuardSetup(t, engine, false)
			f.change = func(op string, n int, dec *c.Decision) {
				if op == tc.operation && n >= tc.check {
					*dec = tc.decision
				}
			}
			f.routeGuardReject(tc.status, tc.code)
			// The recipient is rechecked only after the final notice insert.
			if tc.operation == "instance.patch" {
				if f.recipientReads < 2 {
					t.Fatal("patch was revoked before the final notice was written")
				}
			} else if f.recipientReads != 0 {
				t.Fatal("a rejected branch reached final-stage delivery")
			}
		})
	}

	t.Run("Cycle", func(t *testing.T) {
		f := routeGuardSetup(t, engine, true)
		f.routeGuardReject(422, "lifecycle_routing_cycle")
	})

	t.Run("TransactionRollback", func(t *testing.T) {
		f := routeGuardSetup(t, engine, false)
		ctx := t.Context()
		r := httptest.NewRequestWithContext(ctx, "POST", "/", nil)
		var finalRun string
		err := f.h.withLifecycleTarget(ctx, f.p, f.d.ID, f.record, true, func(tx *sql.Tx, _ c.Decision, d c.Definition, l *c.SchemaLifecycle) error {
			if err := f.h.applyLifecycleTransition(ctx, tx, r, f.p, d, f.record, l.Transitions[0], "提交"); err != nil {
				return err
			}
			// Observe the final automatic step and its effects inside the transaction.
			const emitted = `SELECT r.id FROM af_data_record_lifecycle_runs r
				JOIN af_data_outbox o ON o.id=r.id
				JOIN af_data_lifecycle_computations q ON q.id=o.id
				JOIN af_data_record_notices n ON n.id=r.id
				WHERE r.tenant_id=? AND r.schema_id=? AND r.entity_id=? AND r.to_stage_id=? AND r.automatic=TRUE`
			if err := tx.QueryRowContext(ctx, f.h.platformBind(emitted), d.TenantID, d.ID, f.record, lifecycleDoneStage).Scan(&finalRun); err != nil {
				return err
			}
			// Fail on this record's newly inserted stage key without installing a shared trigger.
			duplicate := "INSERT INTO af_data_record_lifecycles (tenant_id,schema_id,entity_id,stage_id,updated_at,updated_by) VALUES (?,?,?,?," + f.h.platformNow() + ",?)"
			_, err := tx.ExecContext(ctx, f.h.platformBind(duplicate), d.TenantID, d.ID, f.record, lifecycleDraftStage, f.p.Subject)
			return err
		})
		if failure, ok := transactionFailure(platformWriteError(err)); !ok || failure.Code != "constraint_conflict" || finalRun == "" {
			t.Fatalf("expected a duplicate stage key after the final route effects, got %T", err)
		}
		f.routeGuardUnchanged()
		if f.count("SELECT COUNT(*) FROM af_data_lifecycle_computations WHERE id=?", finalRun) != 0 {
			t.Fatal("rolled-back route left a computation")
		}

		// The original transition must remain usable on the same record.
		path := "/" + f.record + "/lifecycle"
		f.call("POST", path+"/transitions", lifecycleTransitionBody(lifecycleSubmitMove, "提交"), "", 204)
		view := mutationDecode[c.RecordLifecycle](t, f.call("GET", path, nil, "", 200))
		if view.StageID != lifecycleDoneStage || len(view.History) != 3 {
			t.Fatal("retry after rollback did not commit exactly one complete path")
		}
	})
}

func routeGuardLifecycle(recipient string, cycle bool) *c.SchemaLifecycle {
	l := lifecycleDeclaration()
	first, second := c.NewID(), c.NewID()
	next, skip, finish, missing, fallback := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	target := lifecycleDoneStage
	if cycle {
		target = first
	}
	l.Stages[2].NotifyAccountIDs = []string{recipient}
	l.Stages[2].ComputeFunctionID = c.NewID()
	l.Transitions[0].To = first
	l.Stages = append(l.Stages,
		c.LifecycleStage{ID: first, Name: "部门判断", Routing: &c.LifecycleRouting{
			Branches: []c.LifecycleBranch{
				{TransitionID: next, When: c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}},
			}, DefaultTransitionID: skip,
		}},
		c.LifecycleStage{ID: second, Name: "编码判断", Routing: &c.LifecycleRouting{
			// Both conditions match. The first match must not bypass the price permission.
			Branches: []c.LifecycleBranch{
				{TransitionID: finish, When: c.Expression{Op: "eq", Field: testFieldCode, Value: raw("ROUTE-GUARD")}},
				{TransitionID: missing, When: c.Expression{Op: "isNull", Field: testFieldPrice}},
			}, DefaultTransitionID: fallback,
		}},
	)
	l.Transitions = append(l.Transitions,
		c.LifecycleTransition{ID: next, Name: "检查编码", From: first, To: second},
		c.LifecycleTransition{ID: skip, Name: "转复核", From: first, To: lifecycleReviewStage},
		c.LifecycleTransition{ID: finish, Name: "匹配编码", From: second, To: target},
		c.LifecycleTransition{ID: missing, Name: "补充价格", From: second, To: lifecycleDraftStage},
		c.LifecycleTransition{ID: fallback, Name: "复核编码", From: second, To: lifecycleReviewStage},
	)
	return l
}

type routeGuardFixture struct {
	*managedMutationTest
	h              *handler
	record         string
	change         func(string, int, *c.Decision)
	recipientReads int
}

func routeGuardSetup(t *testing.T, engine *storage.Engine, cycle bool) *routeGuardFixture {
	t.Helper()
	actor, recipient, service := c.NewID(), c.NewID(), c.NewID()
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	d.Schema.Lifecycle = routeGuardLifecycle(recipient, cycle)
	createManagedReadTable(t, engine, d)
	f := &routeGuardFixture{record: c.NewID(), managedMutationTest: &managedMutationTest{
		t: t, db: engine.DB(), postgres: engine.Capabilities().Driver == "postgresql",
		d: d, p: c.Principal{TenantID: d.TenantID, Subject: actor},
	}}
	// A pre-existing record has no persisted stage, so even a leaked lazy insert is visible.
	rows := managedReadFixture{engine: engine, d: d}
	rows.insert(t, d.TenantID, f.record, map[string]any{testFieldCode: "ROUTE-GUARD", testFieldDept: "D1"})
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/metadata/definitions/"+d.ID ||
			r.Header.Get("Authorization") != "Bearer "+service || r.Header.Get("X-Tenant-ID") != d.TenantID {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"})
	}))
	t.Cleanup(meta.Close)
	checks := map[string]int{}
	auth := authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if p.TenantID != d.TenantID || req.ResourceID != d.ID {
			return c.Decision{}, nil
		}
		if p.Subject == recipient && req.Operation == "instance.read" {
			f.recipientReads++
			return allowed(), nil
		}
		if p.Subject != actor || (req.Operation != "instance.read" && req.Operation != "instance.patch") {
			return c.Decision{}, nil
		}
		dec := allowed()
		dec.ReadFields = []string{"*"}
		if f.change != nil {
			checks[req.Operation]++
			f.change(req.Operation, checks[req.Operation], &dec)
		}
		return dec, nil
	})
	cfg := Config{Engine: engine, MetadataURL: meta.URL, ServiceToken: service, HTTPClient: meta.Client(), Authorizer: auth}
	f.h, f.app = newDataHandler(cfg), NewHandler(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Outbox deletion cascades to the computation queue.
		for _, table := range []string{"af_data_record_notices", "af_data_record_lifecycle_runs", "af_data_record_lifecycles", "af_data_outbox"} {
			stmt := f.h.platformBind("DELETE FROM " + table + " WHERE " + lifecycleStageScope)
			if _, err := f.db.ExecContext(ctx, stmt, d.TenantID, d.ID, f.record); err != nil {
				t.Errorf("clean up route in %s: %T", table, err)
			}
		}
	})
	return f
}

func (f *routeGuardFixture) routeGuardReject(status int, code string) {
	f.t.Helper()
	w := f.call("POST", "/"+f.record+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, "提交"), "", status)
	if got := mutationDecode[c.Error](f.t, w).Code; got != code {
		f.t.Fatalf("route rejection code %q, want %q", got, code)
	}
	f.change = nil
	f.routeGuardUnchanged()
}

func (f *routeGuardFixture) routeGuardUnchanged() {
	f.t.Helper()
	view := mutationDecode[c.RecordLifecycle](f.t, f.call("GET", "/"+f.record+"/lifecycle", nil, "", 200))
	if view.StageID != lifecycleDraftStage || view.Persisted || len(view.History) != 0 ||
		len(view.Available) != 1 || view.Available[0] != lifecycleSubmitMove {
		f.t.Fatal("failed route changed the initial stage, history or available transition")
	}
	for _, table := range []string{"af_data_record_lifecycles", "af_data_record_lifecycle_runs", "af_data_outbox", "af_data_record_notices"} {
		if n := f.count("SELECT COUNT(*) FROM "+table+" WHERE "+lifecycleStageScope, f.d.TenantID, f.d.ID, f.record); n != 0 {
			f.t.Errorf("failed route left %d rows in %s", n, table)
		}
	}
}
