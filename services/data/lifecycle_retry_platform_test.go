package data

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLLifecycleComputeRetry(t *testing.T) {
	testLifecycleComputeRetry(t, "mysql")
}

func TestPostgreSQLLifecycleComputeRetry(t *testing.T) {
	testLifecycleComputeRetry(t, "postgresql")
}

func testLifecycleComputeRetry(t *testing.T, driver string) {
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_MANAGED_TEST_DSN")
	db, pg := engine.DB(), driver == "postgresql"
	bind := func(stmt string) string { return managedSQL(stmt, pg) }
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	d.Schema.Lifecycle = lifecycleDeclaration()
	stage := &d.Schema.Lifecycle.Stages[1]
	stage.ComputeFunctionID = c.NewID()
	stage.ComputeOnUpdate, stage.ComputeOnLinkCreate, stage.ComputeOnLinkDelete = true, true, true
	stage.ComputeInputs = map[string]string{c.NewID(): testFieldCode, c.NewID(): testFieldPrice, c.NewID(): testFieldCode}
	createManagedReadTable(t, engine, d)
	rows := &managedReadFixture{engine: engine, d: d}
	linkID := c.NewID()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// The outbox foreign key also removes the corresponding queue rows.
		for _, table := range []string{"af_data_record_lifecycle_runs", "af_data_outbox"} {
			if _, err := db.ExecContext(ctx, bind("DELETE FROM "+table+" WHERE tenant_id=? AND schema_id=?"), d.TenantID, d.ID); err != nil {
				t.Errorf("clean up %s: %T", table, err)
			}
		}
		if _, err := db.ExecContext(ctx, bind("DELETE FROM af_data_gates WHERE tenant_id=? AND definition_id=?"), d.TenantID, linkID); err != nil {
			t.Error("clean up retry Link gate")
		}
	})
	exec := func(t *testing.T, stmt string, args ...any) {
		t.Helper()
		res, err := db.ExecContext(t.Context(), bind(stmt), args...)
		if err != nil {
			t.Fatalf("prepare retry fixture: %T, state %s", err, postgresErrorCode(err))
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatal("retry fixture did not change exactly one row")
		}
	}

	service, csrf := c.NewID(), digest(c.NewID())
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/metadata/definitions/"+d.ID ||
			r.Header.Get("Authorization") != "Bearer "+service || r.Header.Get("X-Tenant-ID") != d.TenantID {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"})
	}))
	t.Cleanup(meta.Close)
	actor, admin, peer := digest(c.NewID()), digest(c.NewID()), digest(c.NewID())
	users := map[string]c.User{
		actor: {ID: c.NewID(), TenantID: d.TenantID, Enabled: true},
		admin: {ID: c.NewID(), TenantID: d.TenantID, Enabled: true, Administrator: true},
		peer:  {ID: c.NewID(), TenantID: d.TenantID, Enabled: true},
	}
	original := sessionFingerprint(digest(c.NewID()))
	var changeIdentity, revokeRead, revokePatch atomic.Int32
	var hideRead, hidePatch, hidePrice atomic.Bool
	checker := transactionSessionFunc(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		user := users[check.Token]
		if check.Token == "" && check.Method == "GET" {
			switch check.SessionFingerprint {
			case original, sessionFingerprint(actor):
				user = users[actor]
			case sessionFingerprint(peer):
				user = users[peer]
			}
			if changeIdentity.Load() > 0 && changeIdentity.Add(-1) == 0 {
				user = users[peer]
			}
		}
		return c.Session{User: user, CSRFToken: csrf, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	auth := authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if p.TenantID != d.TenantID || req.ResourceID != d.ID {
			return c.Decision{}, nil
		}
		dec := allowed()
		dept := "D1"
		switch req.Operation {
		case "instance.read":
			if revokeRead.Load() > 0 && revokeRead.Add(-1) == 0 {
				return c.Decision{}, nil
			}
			if !hidePrice.Load() {
				dec.ReadFields = append(dec.ReadFields, testFieldPrice)
			}
			if hideRead.Load() {
				dept = "D2"
			}
		case "instance.patch":
			if revokePatch.Load() > 0 && revokePatch.Add(-1) == 0 {
				return c.Decision{}, nil
			}
			if hidePatch.Load() {
				dept = "D2"
			}
		default:
			return c.Decision{}, nil
		}
		dec.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(dept)}
		return dec, nil
	})
	handler := NewHandler(Config{Engine: engine, MetadataURL: meta.URL, HTTPClient: meta.Client(),
		ServiceToken: service, SessionChecker: checker, Authorizer: auth})
	app := ProtectResources(platform.ProtectSessionRoutes(service, false, checker, handler))
	client := func(t *testing.T, cookie string) *pgAdditionClient {
		return &pgAdditionClient{t: t, app: app, tenant: d.TenantID, service: service, cookie: cookie, csrf: csrf}
	}

	type job struct {
		run, record, etag, history, retry string
	}
	// Commit an event and simulate a previous delivery without starting a worker.
	seed := func(t *testing.T, kind, status, failure string) job {
		t.Helper()
		j := job{run: c.NewID(), record: c.NewID()}
		j.etag = rows.insert(t, d.TenantID, j.record, map[string]any{testFieldCode: "A-01", testFieldPrice: "123.450", testFieldDept: "D1"})
		j.history = "/data/schemas/" + d.ID + "/instances/" + j.record + "/lifecycle"
		j.retry = j.history + "/runs/" + j.run + "/retry-compute"
		event := c.RecordTransitionEvent{RunID: j.run, ActorID: users[actor].ID, EventType: kind,
			FromStageID: stage.ID, ToStageID: stage.ID, ComputeFunctionID: stage.ComputeFunctionID, ComputeInputs: stage.ComputeInputs}
		switch kind {
		case "":
			event.FromStageID, event.TransitionID = lifecycleDraftStage, lifecycleSubmitMove
		case c.LifecycleLinkCreated, c.LifecycleLinkDeleted:
			event.LinkID = linkID
		}
		fp := original
		if failure == "browser_session_required" {
			fp = ""
		}
		ctx := t.Context()
		err := engine.WithTx(ctx, func(tx *sql.Tx) error {
			if err := saveLifecycleRun(ctx, tx, d.TenantID, d.ID, j.record, event, "", fp, pg); err != nil || fp == "" {
				return err
			}
			stmt := `UPDATE af_data_lifecycle_computations SET status=?,failure_code=?,invocation_id=id,
				revision=5,retry_generation=2,expires_at=` + lifecycleDueSQL(pg) + `,retry_at=` + lifecycleDueSQL(pg) + ` WHERE id=?`
			_, err := tx.ExecContext(ctx, bind(stmt), status, failure, -60, 3600, j.run)
			return err
		})
		if err != nil {
			t.Fatalf("seed lifecycle retry: %T, state %s", err, postgresErrorCode(err))
		}
		return j
	}
	history := func(t *testing.T, cookie, path string, count int) *c.LifecycleComputeStatus {
		t.Helper()
		w := client(t, cookie).call("GET", path, nil, "", 200)
		view := mutationDecode[c.RecordLifecycle](t, w)
		if len(view.History) != count || count > 0 && view.History[0].Compute == nil {
			t.Fatalf("unexpected lifecycle computation history, got %d rows, want %d", len(view.History), count)
		}
		if count == 0 {
			return nil
		}
		return view.History[0].Compute
	}
	retry := func(t *testing.T, cookie string, j job, status int) {
		t.Helper()
		w := client(t, cookie).call("POST", j.retry, nil, "", status)
		if status == 409 && mutationDecode[c.Error](t, w).Code != "compute_retry_unavailable" {
			t.Fatal("unexpected retry conflict")
		}
	}
	queued := func(t *testing.T, j job, wantFP string, acknowledged bool) {
		t.Helper()
		stmt := `SELECT status,failure_code,fingerprint,invocation_id,revision,retry_generation,
			expires_at,retry_at,` + managedNow(pg) + ` FROM af_data_lifecycle_computations WHERE id=?`
		var status, failure, fp, invocation string
		var revision, generation int
		var expires, due, now time.Time
		if err := db.QueryRowContext(t.Context(), bind(stmt), j.run).Scan(&status, &failure, &fp, &invocation,
			&revision, &generation, &expires, &due, &now); err != nil {
			t.Fatalf("read retried computation: %T", err)
		}
		wantID, wantRevision, wantGeneration := "", 1, 0
		if acknowledged {
			wantID, wantRevision, wantGeneration = j.run, 6, 3
		}
		if status != "pending" || failure != "" || fp != wantFP || invocation != wantID ||
			revision != wantRevision || generation != wantGeneration || due.After(now) || !expires.After(now) || expires.Sub(due) != 15*time.Minute {
			t.Fatal("retry changed identity, advanced incorrectly or failed to renew the delivery window")
		}
	}

	t.Run("ConcurrentActorRetry", func(t *testing.T) {
		j := seed(t, "", "timed_out", "execution_timeout")
		if before := history(t, actor, j.history, 1); !before.RetryAllowed || before.InvocationID != j.run || before.Status != "timed_out" {
			t.Fatal("actor cannot see the original invocation")
		}
		var codes [2]int
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range codes {
			wg.Go(func() {
				const origin = "http://workbench.test"
				req := httptest.NewRequestWithContext(t.Context(), "POST", origin+j.retry, nil)
				req.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: actor})
				req.Header.Set("Origin", origin)
				req.Header.Set("X-CSRF-Token", csrf)
				w := httptest.NewRecorder()
				<-start
				app.ServeHTTP(w, req)
				codes[i] = w.Code
			})
		}
		close(start)
		wg.Wait()
		if codes != [2]int{204, 409} && codes != [2]int{409, 204} {
			t.Fatalf("unexpected concurrent retry responses: %v", codes)
		}
		queued(t, j, sessionFingerprint(actor), true)
		if after := history(t, actor, j.history, 1); after.RetryAllowed || after.InvocationID != j.run || after.Status != "pending" || after.FailureCode != "" {
			t.Fatal("history did not follow the retried invocation")
		}
	})

	t.Run("AdministratorAndSession", func(t *testing.T) {
		j := seed(t, c.LifecycleUpdated, "interrupted", "interrupted")
		if other := history(t, peer, j.history, 1); other.RetryAllowed || other.InvocationID != "" {
			t.Fatal("another reader obtained retry rights or the invocation ID")
		}
		if manager := history(t, admin, j.history, 1); !manager.RetryAllowed || manager.InvocationID != "" {
			t.Fatal("administrator history did not separate retry rights from result access")
		}
		retry(t, peer, j, 409)
		bad := client(t, actor)
		bad.csrf = digest(c.NewID())
		bad.call("POST", j.retry, nil, "", 403)
		retry(t, digest(c.NewID()), j, 401)
		retry(t, admin, j, 204)
		queued(t, j, original, true)

		j = seed(t, "", "failed", "browser_session_required")
		if history(t, admin, j.history, 1).RetryAllowed || !history(t, actor, j.history, 1).RetryAllowed {
			t.Fatal("only the actor can supply the missing session")
		}
		retry(t, admin, j, 409)
		// A trusted principal without a browser cookie cannot reauthorize the job.
		f := &managedMutationTest{t: t, d: d, app: handler, p: c.Principal{TenantID: d.TenantID, Subject: users[actor].ID}}
		path := "/" + j.record + "/lifecycle/runs/" + j.run + "/retry-compute"
		if mutationDecode[c.Error](t, f.call("POST", path, nil, "", 403)).Code != "browser_session_required" {
			t.Fatal("retry did not require a browser session")
		}
		retry(t, actor, j, 204)
		queued(t, j, sessionFingerprint(actor), false)
	})

	t.Run("RowAccessAndRollback", func(t *testing.T) {
		j := seed(t, "", "canceled", "canceled")
		other := seed(t, "", "failed", "delivery_expired")
		client(t, actor).call("POST", other.history+"/runs/"+j.run+"/retry-compute", nil, "", 409)
		for _, hide := range []*atomic.Bool{&hideRead, &hidePatch} {
			hide.Store(true)
			retry(t, actor, j, 404)
			hide.Store(false)
		}
		for _, revoke := range []*atomic.Int32{&revokeRead, &revokePatch} {
			revoke.Store(2) // Lose authorization after the queue update.
			retry(t, actor, j, 403)
		}
		if before := history(t, actor, j.history, 1); before.Status != "canceled" || !before.RetryAllowed {
			t.Fatal("authorization failure changed the computation")
		}
		retry(t, actor, j, 204)
		queued(t, j, sessionFingerprint(actor), true)
	})

	t.Run("IneligibleAndExpired", func(t *testing.T) {
		for _, status := range []string{"pending", "queued", "running", "succeeded", "failed"} {
			code := ""
			if status == "failed" {
				code = invalidLifecycleEvent
			}
			j := seed(t, "", status, code)
			if history(t, actor, j.history, 1).RetryAllowed {
				t.Fatalf("unexpected retry for %s", status)
			}
			retry(t, actor, j, 409)
		}
		// Only age the outbox event. The history row is still new, but
		// eligibility must match the update even at exactly 29 days.
		const windowHours = 29 * 24
		for _, hours := range []int{windowHours - 1, windowHours, windowHours + 1} {
			j := seed(t, "", "failed", "delivery_expired")
			exec(t, "UPDATE af_data_outbox SET created_at="+lifecycleDueSQL(pg)+" WHERE tenant_id=? AND schema_id=? AND id=?",
				-hours*60*60, d.TenantID, d.ID, j.run)
			if history(t, actor, j.history, 1).RetryAllowed != (hours < windowHours) {
				t.Fatalf("wrong retry eligibility at %d hours", hours)
			}
			if hours >= windowHours {
				retry(t, actor, j, 409)
				retry(t, admin, j, 409)
			} else {
				retry(t, actor, j, 204)
				queued(t, j, sessionFingerprint(actor), true)
			}
		}
	})

	t.Run("LinkScopeAndGate", func(t *testing.T) {
		created := seed(t, c.LifecycleLinkCreated, "failed", "delivery_expired")
		deleted := seed(t, c.LifecycleLinkDeleted, "failed", "delivery_expired")
		retry(t, actor, created, 409)
		const gate = `INSERT INTO af_data_gates(tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature)
			VALUES (?,?,?,'',?,'blocked','{}',?)`
		exec(t, gate, d.TenantID, linkID, digest(linkID), c.NewID(), digest(linkID))
		retry(t, actor, deleted, 409)
		exec(t, "UPDATE af_data_gates SET status='ready' WHERE tenant_id=? AND definition_id=?", d.TenantID, linkID)
		for _, j := range []job{created, deleted} {
			path := j.history + "?includeLinkEvents=true"
			history(t, actor, j.history, 0)
			history(t, admin, path, 0)
			if !history(t, actor, path, 1).RetryAllowed {
				t.Fatal("link actor cannot retry a visible event")
			}
			retry(t, admin, j, 409)
			retry(t, actor, j, 204)
			queued(t, j, sessionFingerprint(actor), true)
		}
	})

	t.Run("RecordInputAndRechecks", func(t *testing.T) {
		j := seed(t, "", "failed", "delivery_expired")
		retry(t, admin, j, 204)
		const path = "/internal/execution/lifecycle-record"
		read := func(fp string, status int, code string) *httptest.ResponseRecorder {
			t.Helper()
			input := c.LifecycleRecordInputRequest{SchemaID: d.ID, RunID: j.run, SessionFingerprint: fp}
			w := client(t, "").call("POST", path, input, "", status)
			if status != 200 && mutationDecode[c.Error](t, w).Code != code {
				t.Fatalf("expected lifecycle input error %s", code)
			}
			return w
		}
		w := read(original, 200, "")
		snapshot := mutationDecode[c.ActionRecordSnapshot](t, w)
		if w.Header().Get("Cache-Control") != "no-store" || snapshot.ETag != j.etag || len(snapshot.Values) != 2 ||
			string(snapshot.Values[testFieldCode]) != `"A-01"` || string(snapshot.Values[testFieldPrice]) != `"123.450"` {
			t.Fatal("record input did not return the current ETag and only the bound fields")
		}
		read("bad", 422, "invalid_lifecycle_inputs")
		read(digest(c.NewID()), 401, "unauthenticated")
		read(sessionFingerprint(peer), 403, "invalid_lifecycle_inputs")
		hideRead.Store(true)
		read(original, 404, "not_found")
		hideRead.Store(false)
		hidePrice.Store(true)
		read(original, 403, "record_fields_unavailable")
		hidePrice.Store(false)
		revokeRead.Store(2)
		read(original, 403, "forbidden")
		changeIdentity.Store(2)
		read(original, 403, "invalid_execution_context")
		read(original, 200, "")

		// Model an older event whose parameter binding no longer matches.
		old := c.RecordTransitionEvent{RunID: j.run, ActorID: users[actor].ID, FromStageID: lifecycleDraftStage,
			ToStageID: stage.ID, TransitionID: lifecycleSubmitMove, ComputeFunctionID: stage.ComputeFunctionID,
			ComputeInputs: map[string]string{c.NewID(): testFieldDept}}
		const replace = "UPDATE af_data_outbox SET payload=? WHERE tenant_id=? AND schema_id=? AND id=?"
		exec(t, replace, string(mustMutationJSON(t, old)), d.TenantID, d.ID, j.run)
		read(original, 409, "lifecycle_binding_changed")
		old.RunID, old.ComputeInputs = c.NewID(), stage.ComputeInputs
		exec(t, replace, string(mustMutationJSON(t, old)), d.TenantID, d.ID, j.run)
		read(original, 403, "invalid_lifecycle_inputs")
	})
}
