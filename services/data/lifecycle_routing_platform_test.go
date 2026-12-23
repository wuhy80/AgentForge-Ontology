package data

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Model two Data processes with separate admission queues sharing one database.
// A shared single-slot limiter can serialize both calls or return 429 before
// the second transaction reaches the record lock.
func independentDataTestHandler(cfg Config) http.Handler {
	limiter := &dataResourceLimiter{
		slots:   make(chan struct{}, c.MaxDataConcurrentRequests),
		pending: make(chan struct{}, c.MaxDataQueuedRequests),
	}
	return limiter.protect(newDataHandler(cfg).routes())
}

func TestMySQLLifecycleRoutingPlatform(t *testing.T) {
	testLifecycleRoutingPlatform(t, "mysql")
}

func TestPostgreSQLLifecycleRoutingPlatform(t *testing.T) {
	testLifecycleRoutingPlatform(t, "postgresql")
}

func testLifecycleRoutingPlatform(t *testing.T, driver string) {
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_MANAGED_TEST_DSN")
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	d.Schema.Properties[1].Precision, d.Schema.Properties[1].Scale = 21, 3
	const boundary, above = "9007199254740993.001", "9007199254740993.002"
	high := c.Expression{Op: "gt", Field: testFieldPrice, Value: raw(boundary)}
	d1 := c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}
	selected := c.Expression{Op: "or", Args: []c.Expression{
		d1, {Op: "in", Field: testFieldDept, Value: raw([]string{"D2", "D3"})},
	}}

	amount, department := c.NewID(), c.NewID()
	l := lifecycleDeclaration()
	l.Transitions[0].To = amount
	submit := l.Transitions[0]
	classify := c.LifecycleTransition{ID: c.NewID(), Name: "部门分流", From: amount, To: department}
	other := c.LifecycleTransition{ID: c.NewID(), Name: "其他高额", From: amount, To: lifecycleReviewStage}
	normal := c.LifecycleTransition{ID: c.NewID(), Name: "普通结案", From: amount, To: lifecycleDoneStage}
	direct := c.LifecycleTransition{ID: c.NewID(), Name: "直接结案", From: department, To: lifecycleDoneStage}
	review := c.LifecycleTransition{ID: c.NewID(), Name: "部门复核", From: department, To: lifecycleReviewStage}
	// Branch order wins even when the broader transition is declared first.
	l.Transitions = append(l.Transitions, other, classify, normal, direct, review)
	l.Stages = append(l.Stages,
		c.LifecycleStage{ID: amount, Name: "金额判断", Routing: &c.LifecycleRouting{
			Branches: []c.LifecycleBranch{
				{TransitionID: classify.ID, When: c.Expression{Op: "and", Args: []c.Expression{high, selected}}},
				{TransitionID: other.ID, When: high},
			},
			DefaultTransitionID: normal.ID,
		}},
		c.LifecycleStage{ID: department, Name: "部门判断", Routing: &c.LifecycleRouting{
			Branches:            []c.LifecycleBranch{{TransitionID: direct.ID, When: d1}},
			DefaultTransitionID: review.ID,
		}},
	)
	d.Schema.Lifecycle = l
	createManagedReadTable(t, engine, d)
	postgres := driver == "postgresql"
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_record_lifecycle_runs", "af_data_record_lifecycles",
			"af_data_record_history", "af_data_outbox", "af_data_idempotency"} {
			stmt := "DELETE FROM " + table + " WHERE tenant_id=? AND schema_id=?"
			if _, err := engine.DB().ExecContext(ctx, managedSQL(stmt, postgres), d.TenantID, d.ID); err != nil {
				t.Errorf("clean up routing fixture in %s: %T", table, err)
			}
		}
	})
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/metadata/definitions/"+d.ID || r.Header.Get("X-Tenant-ID") != d.TenantID {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, c.CurrentDefinition{Definition: d, Status: "active", ETag: digest(d)})
	}))
	t.Cleanup(meta.Close)
	actor := c.Principal{TenantID: d.TenantID, Subject: c.NewID()}
	auth := authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		dec := allowed()
		dec.Allow = p.TenantID == d.TenantID && p.Subject == actor.Subject && req.ResourceID == d.ID
		dec.ReadFields = append(dec.ReadFields, testFieldPrice)
		return dec, nil
	})
	cfg := Config{Engine: engine, MetadataURL: meta.URL, ServiceToken: c.NewID(), Authorizer: auth}
	app := NewHandler(cfg)

	for _, tc := range []struct {
		name, dept string
		price      any
		concurrent bool
		path       []c.LifecycleTransition
	}{
		{"ExactBoundary", "D2", boundary, false, []c.LifecycleTransition{submit, normal}},
		{"NestedInAboveBoundary", "D2", above, false, []c.LifecycleTransition{submit, classify, review}},
		{"NestedMiss", "D4", above, false, []c.LifecycleTransition{submit, other}},
		{"NullDefault", "D2", nil, false, []c.LifecycleTransition{submit, normal}},
		{"OrderedMultiHop", "D1", above, false, []c.LifecycleTransition{submit, classify, direct}},
		{"ConcurrentTransitions", "D1", above, true, []c.LifecycleTransition{submit, classify, direct}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &managedMutationTest{t: t, db: engine.DB(), postgres: postgres, d: d, p: actor, app: app}
			values := mutationValues(tc.name)
			values[testFieldDept], values[testFieldPrice] = raw(tc.dept), raw(tc.price)
			row := f.instance(f.call("POST", "", c.WriteRequest{IdempotencyKey: c.NewID(), Values: values}, "", 201))
			path := "/" + row.ID + "/lifecycle"
			body := lifecycleTransitionBody(submit.ID, "  提交分流  ")
			if tc.concurrent {
				data := mustMutationJSON(t, body)
				start := make(chan struct{})
				var wg sync.WaitGroup
				var codes [2]int
				for i := range codes {
					client := *f
					client.app = independentDataTestHandler(cfg)
					wg.Go(func() {
						<-start
						codes[i] = client.request("POST", path+"/transitions", data, "").Code
					})
				}
				close(start)
				wg.Wait()
				slices.Sort(codes[:])
				if codes != [2]int{204, 409} {
					t.Fatalf("concurrent routing returned %v", codes)
				}
			} else {
				f.call("POST", path+"/transitions", body, "", 204)
			}

			view := mutationDecode[c.RecordLifecycle](t, f.call("GET", path, nil, "", 200))
			final := tc.path[len(tc.path)-1].To
			var available []string
			if final == lifecycleReviewStage {
				available = []string{lifecycleFinishMove}
			}
			if !view.Persisted || view.StageUnknown || view.StageID != final || !slices.Equal(view.Available, available) ||
				view.Truncated || len(view.History) != len(tc.path) {
				t.Fatalf("unexpected route: stage=%s available=%v history=%d", view.StageID, view.Available, len(view.History))
			}
			for i, move := range tc.path {
				run := view.History[len(tc.path)-1-i]
				note := ""
				if i == 0 {
					note = "提交分流"
				}
				if run.TransitionID != move.ID || run.From != move.From || run.To != move.To || run.Name != move.Name ||
					run.Automatic != (i > 0) || run.Note != note || !uuidPattern.MatchString(run.ID) || run.At == "" {
					t.Fatalf("step %d: got transition %s (automatic=%v), want %s", i, run.TransitionID, run.Automatic, move.Name)
				}
			}
			const events = "SELECT COUNT(*) FROM af_data_outbox WHERE " + lifecycleStageScope + " AND event_type=?"
			if n := f.count(events, d.TenantID, d.ID, row.ID, c.LifecycleTransitioned); n != len(tc.path) {
				t.Fatalf("got %d transition events, want %d", n, len(tc.path))
			}
		})
	}
}
