package data

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLManagedLifecycle(t *testing.T) {
	testManagedLifecycle(t, "mysql")
}

func TestPostgreSQLManagedLifecycle(t *testing.T) {
	testManagedLifecycle(t, "postgresql")
}

func testManagedLifecycle(t *testing.T, driver string) {
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_MANAGED_TEST_DSN")
	db, postgres := engine.DB(), driver == "postgresql"
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	l := lifecycleDeclaration()
	draftFn, reviewFn := c.NewID(), c.NewID()
	l.Stages[0].ComputeFunctionID, l.Stages[0].ComputeOnCreate, l.Stages[0].ComputeOnUpdate = draftFn, true, true
	l.Stages[1].ComputeFunctionID = reviewFn
	d.Schema.Lifecycle = l
	createManagedReadTable(t, engine, d)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Both stores cascade from this tenant's outbox IDs to the computation queue.
		for _, table := range []string{"af_data_record_notices", "af_data_record_follows", "af_data_record_lifecycle_runs",
			"af_data_record_lifecycles", "af_data_record_history", "af_data_outbox", "af_data_idempotency"} {
			stmt := "DELETE FROM " + table + " WHERE tenant_id=? AND schema_id=?"
			if _, err := db.ExecContext(ctx, managedSQL(stmt, postgres), d.TenantID, d.ID); err != nil {
				t.Errorf("clean up lifecycle fixture in %s: %T", table, err)
			}
		}
	})

	service, actor, follower := c.NewID(), c.NewID(), c.NewID()
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/metadata/definitions/"+d.ID ||
			r.Header.Get("Authorization") != "Bearer "+service || r.Header.Get("X-Tenant-ID") != d.TenantID {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"})
	}))
	t.Cleanup(meta.Close)
	read, patch := allowed(), allowed()
	var revokeAfter atomic.Int32
	auth := authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if p.TenantID != d.TenantID || req.ResourceID != d.ID {
			return c.Decision{}, nil
		}
		if p.Subject == follower && req.Operation == "instance.read" {
			return allowed(), nil
		}
		if p.Subject != actor {
			return c.Decision{}, nil
		}
		switch req.Operation {
		case "instance.read":
			return read, nil
		case "instance.patch":
			if revokeAfter.Load() > 0 && revokeAfter.Add(-1) == 0 {
				return c.Decision{}, nil
			}
			return patch, nil
		case "instance.create", "instance.delete":
			return allowed(), nil
		}
		return c.Decision{}, nil
	})
	cookies := map[string]string{actor: digest(c.NewID()), follower: digest(c.NewID())}
	csrf := digest(c.NewID())
	checker := transactionSessionFunc(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		for subject, cookie := range cookies {
			if check.Token == cookie {
				user := c.User{TenantID: d.TenantID, ID: subject, Enabled: true}
				return c.Session{User: user, CSRFToken: csrf, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
			}
		}
		return c.Session{}, nil
	})
	cfg := Config{Engine: engine, MetadataURL: meta.URL, ServiceToken: service, HTTPClient: meta.Client(), Authorizer: auth, SessionChecker: checker}
	app := platform.ProtectSessionRoutes(service, false, checker, NewHandler(cfg))
	client := func(t *testing.T, subject string) *managedMutationTest {
		browser := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("Origin", "http://"+r.Host)
			r.Header.Set("X-CSRF-Token", csrf)
			r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: cookies[subject]})
			app.ServeHTTP(w, r)
		})
		return &managedMutationTest{t: t, db: db, postgres: postgres, d: d, app: browser,
			p: c.Principal{TenantID: d.TenantID, Subject: subject}}
	}

	submit := lifecycleTransitionBody(lifecycleSubmitMove, "  提交核对  ")
	finish := lifecycleTransitionBody(lifecycleFinishMove, "")
	const transitions = "SELECT COUNT(*) FROM af_data_outbox WHERE " + lifecycleStageScope + " AND event_type=?"
	const notices = "SELECT COUNT(*) FROM af_data_record_notices WHERE " + lifecycleStageScope
	const queued = `SELECT COUNT(*) FROM af_data_lifecycle_computations q JOIN af_data_outbox o ON o.id=q.id
		WHERE o.tenant_id=? AND o.schema_id=? AND o.entity_id=?`

	t.Run("MutationAndTransitions", func(t *testing.T) {
		f := client(t, actor)
		row := f.create("LIFECYCLE")
		path := "/" + row.ID
		target := path + "/lifecycle/transitions"
		fingerprint := sessionFingerprint(cookies[actor])
		created := managedLifecycleView(f, row.ID, lifecycleDraftStage, true, 1, lifecycleSubmitMove)[0]
		checkManagedLifecycleEvent(f, row.ID, created, c.RecordTransitionEvent{
			EventType: c.LifecycleCreated, ToStageID: lifecycleDraftStage, ComputeFunctionID: draftFn,
		}, fingerprint)

		change := c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw("D2")}}
		tag := strconv.Quote(row.ETag)
		next := f.instance(f.call("PATCH", path, change, tag, 200))
		f.call("PATCH", path, change, tag, 412)
		stored := f.instance(f.call("GET", path, nil, "", 200))
		if next.ID != row.ID || next.ETag == row.ETag || stored.ETag != next.ETag || string(stored.Values[testFieldDept]) != `"D2"` {
			t.Fatal("invalid revision after lifecycle record update")
		}
		history := managedLifecycleView(f, row.ID, lifecycleDraftStage, true, 2, lifecycleSubmitMove)
		updated := history[0]
		if history[1].ID != created.ID {
			t.Fatal("update lost the creation event")
		}
		checkManagedLifecycleEvent(f, row.ID, updated, c.RecordTransitionEvent{
			EventType: c.LifecycleUpdated, FromStageID: lifecycleDraftStage, ToStageID: lifecycleDraftStage, ComputeFunctionID: draftFn,
		}, fingerprint)

		f.call("POST", target, lifecycleTransitionBody(c.NewID(), ""), "", 422)
		f.call("POST", target, lifecycleTransitionBody(lifecycleSubmitMove, strings.Repeat("注", c.MaxLifecycleNoteRunes+1)), "", 422)
		f.call("POST", target, finish, "", 409)
		f.call("PUT", path+"/follow", nil, "", 204)
		client(t, follower).call("PUT", path+"/follow", nil, "", 204)
		body := mustMutationJSON(t, submit)
		var codes [2]int
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range codes {
			wg.Go(func() {
				<-start
				codes[i] = f.request("POST", target, body, "").Code
			})
		}
		close(start)
		wg.Wait()
		slices.Sort(codes[:])
		if codes != [2]int{204, 409} {
			t.Fatalf("concurrent transitions returned %v", codes)
		}
		stale := f.call("POST", target, submit, "", 409)
		if mutationDecode[c.Error](t, stale).Code != "lifecycle_stage_mismatch" {
			t.Fatal("replayed transition did not report the stale stage")
		}
		history = managedLifecycleView(f, row.ID, lifecycleReviewStage, true, 3, lifecycleFinishMove)
		moved := history[0]
		if moved.Note != "提交核对" || moved.Name != l.Transitions[0].Name || history[1].ID != updated.ID || history[2].ID != created.ID {
			t.Fatal("transition did not preserve the note and ordered history")
		}
		checkManagedLifecycleEvent(f, row.ID, moved, c.RecordTransitionEvent{
			TransitionID: lifecycleSubmitMove, FromStageID: lifecycleDraftStage, ToStageID: lifecycleReviewStage, ComputeFunctionID: reviewFn,
		}, fingerprint)
		if f.count(transitions, d.TenantID, d.ID, row.ID, c.LifecycleTransitioned) != 1 ||
			f.count(notices, d.TenantID, d.ID, row.ID) != 1 ||
			f.count(notices+" AND subject_id=? AND id=? AND kind=?", d.TenantID, d.ID, row.ID, follower, moved.ID, lifecycleNoticeKind) != 1 {
			t.Fatal("expected one committed transition and one notice to the other follower")
		}

		// Only the draft stage opts in to updates. Entering the final stage has no computation.
		change.Values[testFieldDept] = raw("D3")
		last := f.instance(f.call("PATCH", path, change, strconv.Quote(next.ETag), 200))
		f.call("POST", target, finish, "", 204)
		history = managedLifecycleView(f, row.ID, lifecycleDoneStage, true, 4)
		if history[1].ID != moved.ID || f.count(queued, d.TenantID, d.ID, row.ID) != 3 {
			t.Fatal("expected computations only for creation, the draft update and the first transition")
		}
		checkManagedLifecycleEvent(f, row.ID, history[0], c.RecordTransitionEvent{
			TransitionID: lifecycleFinishMove, FromStageID: lifecycleReviewStage, ToStageID: lifecycleDoneStage,
		}, "")

		f.call("DELETE", path, nil, strconv.Quote(last.ETag), 204)
		f.call("GET", path, nil, "", 404)
		f.call("GET", path+"/lifecycle", nil, "", 404)
		for _, table := range []string{"af_data_record_lifecycles", "af_data_record_lifecycle_runs", "af_data_record_notices", "af_data_record_follows"} {
			if f.count("SELECT COUNT(*) FROM "+table+" WHERE "+lifecycleStageScope, d.TenantID, d.ID, row.ID) != 0 {
				t.Fatalf("delete left record data in %s", table)
			}
		}
	})

	t.Run("AuthorizationRollback", func(t *testing.T) {
		f := client(t, actor)
		row := f.create("RESTRICTED")
		path := "/" + row.ID + "/lifecycle"
		target := path + "/transitions"
		client(t, follower).call("PUT", "/"+row.ID+"/follow", nil, "", 204)
		t.Cleanup(func() {
			read, patch = allowed(), allowed()
			revokeAfter.Store(0)
		})
		patch = c.Decision{}
		managedLifecycleView(f, row.ID, lifecycleDraftStage, true, 1)
		f.call("POST", target, submit, "", 403)
		hidden := allowed()
		hidden.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("OTHER")}
		patch = hidden
		managedLifecycleView(f, row.ID, lifecycleDraftStage, true, 1)
		f.call("POST", target, submit, "", 404)
		patch, read = allowed(), hidden
		f.call("GET", path, nil, "", 404)
		f.call("POST", target, submit, "", 404)
		read = c.Decision{}
		f.call("GET", path, nil, "", 403)

		// Revoke patch access during the final check, after the transition inserts.
		read = allowed()
		revokeAfter.Store(2)
		f.call("POST", target, submit, "", 403)
		managedLifecycleView(f, row.ID, lifecycleDraftStage, true, 1, lifecycleSubmitMove)
		if f.count(transitions, d.TenantID, d.ID, row.ID, c.LifecycleTransitioned) != 0 ||
			f.count(queued, d.TenantID, d.ID, row.ID) != 1 ||
			f.count(notices, d.TenantID, d.ID, row.ID) != 0 {
			t.Fatal("rejected transition changed the outbox, computation queue or notifications")
		}
	})

	t.Run("LegacyRecord", func(t *testing.T) {
		f := client(t, actor)
		id := c.NewID()
		rows := managedReadFixture{engine: engine, d: d}
		rows.insert(t, d.TenantID, id, map[string]any{testFieldCode: "LEGACY", testFieldDept: "D1"})
		managedLifecycleView(f, id, lifecycleDraftStage, false, 0, lifecycleSubmitMove)
		const stages = "SELECT COUNT(*) FROM af_data_record_lifecycles WHERE " + lifecycleStageScope
		if f.count(stages, d.TenantID, d.ID, id) != 0 {
			t.Fatal("reading a legacy record persisted its initial stage")
		}
		path := "/" + id + "/lifecycle"
		f.call("POST", path+"/transitions", submit, "", 204)
		first := managedLifecycleView(f, id, lifecycleReviewStage, true, 1, lifecycleFinishMove)[0]

		// A stage removed from the current definition must not reset to the initial stage.
		unknown := c.NewID()
		const replace = "UPDATE af_data_record_lifecycles SET stage_id=? WHERE " + lifecycleStageScope
		if _, err := db.ExecContext(t.Context(), managedSQL(replace, postgres), unknown, d.TenantID, d.ID, id); err != nil {
			t.Fatalf("seed retired lifecycle stage: %T", err)
		}
		w := f.call("POST", path+"/transitions", finish, "", 409)
		view := mutationDecode[c.RecordLifecycle](t, f.call("GET", path, nil, "", 200))
		if mutationDecode[c.Error](t, w).Code != "lifecycle_stage_unknown" || !view.Persisted || !view.StageUnknown ||
			view.StageID != unknown || len(view.Available) != 0 || len(view.History) != 1 || view.History[0].ID != first.ID {
			t.Fatal("unknown stage was not preserved or allowed a transition")
		}
	})
}

func managedLifecycleView(f *managedMutationTest, id, stage string, persisted bool, runs int, available ...string) []c.LifecycleRun {
	f.t.Helper()
	w := f.call("GET", "/"+id+"/lifecycle", nil, "", 200)
	view := mutationDecode[c.RecordLifecycle](f.t, w)
	if w.Header().Get("Cache-Control") != "no-store" || view.Persisted != persisted || (view.UpdatedAt != "") != persisted ||
		view.StageID != stage || view.StageUnknown || view.Truncated || len(view.Approvals) != 0 ||
		len(view.Stages) != 3 || len(view.Transitions) != 2 || !slices.Equal(view.Available, available) || len(view.History) != runs {
		f.t.Fatalf("unexpected lifecycle view: stage=%s persisted=%v available=%v history=%d", view.StageID, view.Persisted, view.Available, len(view.History))
	}
	for _, s := range view.Stages {
		if s.ComputeFunctionID != "" || len(s.ComputeInputs) != 0 {
			f.t.Fatal("lifecycle view exposed computation bindings")
		}
	}
	return view.History
}

func checkManagedLifecycleEvent(f *managedMutationTest, record string, run c.LifecycleRun, want c.RecordTransitionEvent, fingerprint string) {
	f.t.Helper()
	if !uuidPattern.MatchString(run.ID) || run.At == "" || run.Automatic || run.NotificationFailed ||
		run.EventType != want.EventType || run.TransitionID != want.TransitionID || run.From != want.FromStageID || run.To != want.ToStageID {
		f.t.Fatal("lifecycle history does not describe the committed event")
	}
	const lookup = `SELECT o.event_type,o.payload,COALESCE(q.status,''),COALESCE(q.fingerprint,'')
		FROM af_data_outbox o LEFT JOIN af_data_lifecycle_computations q ON q.id=o.id
		WHERE o.tenant_id=? AND o.schema_id=? AND o.entity_id=? AND o.id=?`
	var eventType, payload, status, storedFingerprint string
	err := f.db.QueryRowContext(f.t.Context(), managedSQL(lookup, f.postgres), f.d.TenantID, f.d.ID, record, run.ID).
		Scan(&eventType, &payload, &status, &storedFingerprint)
	if err != nil {
		f.t.Fatalf("read lifecycle outbox and computation: %T", err)
	}
	want.RunID, want.ActorID = run.ID, f.p.Subject
	wantType := want.EventType
	if wantType == "" {
		wantType = c.LifecycleTransitioned
	}
	var event c.RecordTransitionEvent
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.DisallowUnknownFields()
	if eventType != wantType || decoder.Decode(&event) != nil || !reflect.DeepEqual(event, want) {
		f.t.Fatalf("unexpected payload or type for %s", wantType)
	}
	if want.ComputeFunctionID == "" {
		if run.Compute != nil || status != "" {
			f.t.Fatal("unexpected computation for a stage with no function")
		}
	} else if run.Compute == nil || run.Compute.Status != "pending" || run.Compute.FailureCode != "" ||
		status != "pending" || storedFingerprint != fingerprint || fingerprint == "" {
		f.t.Fatalf("expected a pending computation bound to the original session for %s", wantType)
	}
}
