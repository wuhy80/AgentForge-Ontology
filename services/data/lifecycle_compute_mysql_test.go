package data

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (f *mutationFixture) addLifecycleTestEvent(t *testing.T, id, tenant, payload string) {
	t.Helper()
	db := f.engine.DB()
	if _, err := db.Exec(`INSERT INTO af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload)
		VALUES (?,?,?,?,'record.lifecycle.transitioned',?)`, id, tenant, f.current.Definition.ID, c.NewID(), payload); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec("DELETE FROM af_data_outbox WHERE id=?", id); err != nil {
			t.Error(err)
		}
	})
}

func TestMySQLDamagedLifecycleEventsDoNotBlockOtherTenants(t *testing.T) {
	f := newMutationFixture(t)
	db := f.engine.DB()
	otherTenant, healthy := c.NewID(), c.NewID()
	damaged, mismatched := c.NewID(), c.NewID()
	healthyEvent := string(mustMutationJSON(t, c.RecordTransitionEvent{
		RunID: healthy, ActorID: c.NewID(), TransitionID: c.NewID(), FromStageID: c.NewID(), ToStageID: c.NewID(), ComputeFunctionID: c.NewID(),
	}))
	for _, event := range []struct{ tenant, id, payload, due string }{
		{f.p.TenantID, damaged, `{"computeFunctionId":[]}`, "2000-01-01"},
		{f.p.TenantID, mismatched, healthyEvent, "2000-01-02"},
		{otherTenant, healthy, healthyEvent, "2000-01-03"},
	} {
		f.addLifecycleTestEvent(t, event.id, event.tenant, event.payload)
		if _, err := db.Exec(`INSERT INTO af_data_lifecycle_computations (id,fingerprint,expires_at,retry_at,status)
			VALUES (?,'',UTC_TIMESTAMP(6)+INTERVAL 15 MINUTE,?,'pending')`, event.id, event.due); err != nil {
			t.Fatal(err)
		}
	}
	requests := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var delivery c.LifecycleComputeDelivery
		if err := json.NewDecoder(r.Body).Decode(&delivery); err != nil {
			t.Error(err)
		}
		requests <- r.Header.Get("X-Tenant-ID")
		writeJSON(w, 200, c.LifecycleComputeStatus{InvocationID: delivery.Event.RunID, Status: "succeeded"})
	}))
	defer server.Close()
	f.core.cfg.ExecutionURL = server.URL
	for _, id := range []string{damaged, mismatched, healthy} {
		if err := f.core.deliverLifecycleComputation(t.Context()); err != nil {
			t.Fatal(err)
		}
		var status, code, invocation string
		if err := db.QueryRow("SELECT status,failure_code,invocation_id FROM af_data_lifecycle_computations WHERE id=?", id).Scan(&status, &code, &invocation); err != nil {
			t.Fatal(err)
		}
		if id == healthy {
			if status != "succeeded" || code != "" || invocation != healthy {
				t.Fatalf("healthy delivery: %q %q %q", status, code, invocation)
			}
		} else if status != "failed" || code != invalidLifecycleEvent || invocation != "" {
			t.Fatalf("damaged delivery: %q %q %q", status, code, invocation)
		}
	}
	if len(requests) != 1 || <-requests != otherTenant {
		t.Fatal("expected only the healthy tenant's delivery at Execution")
	}
}

func TestMySQLUnconfirmedLifecycleReceipts(t *testing.T) {
	f := newMutationFixture(t)
	db := f.engine.DB()
	for _, tc := range []struct {
		name, reply       string
		accepted, expired bool
	}{
		{"different run", `{"status":"succeeded","invocationId":"other"}`, false, true},
		{"invalid state after admission", `{"status":"unknown","invocationId":"other"}`, true, true},
		{"invalid field after admission", `{"invocationId":"other","status":[]}`, true, true},
		{"oversized failure code", `{"status":"failed","invocationId":"RUN","failureCode":"` + strings.Repeat("x", 65) + `"}`, true, false},
		{"two receipts", `{"status":"succeeded","invocationId":"RUN"} {}`, false, false},
		{"oversized receipt", `{"status":"succeeded","invocationId":"RUN"}` + strings.Repeat(" ", 4096), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := c.NewID()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, strings.ReplaceAll(tc.reply, "RUN", id))
			}))
			defer server.Close()
			f.core.cfg.ExecutionURL = server.URL
			f.addLifecycleTestEvent(t, id, f.p.TenantID, string(mustMutationJSON(t, c.RecordTransitionEvent{RunID: id})))
			state, confirmedID, hours := "pending", "", 1
			if tc.accepted {
				state, confirmedID = "queued", id
			}
			if tc.expired {
				hours = -2
			}
			if _, err := db.Exec(`INSERT INTO af_data_lifecycle_computations (id,fingerprint,expires_at,retry_at,status,invocation_id)
				VALUES (?,'',UTC_TIMESTAMP(6)+INTERVAL ? HOUR,'2000-01-01',?,?)`, id, hours, state, confirmedID); err != nil {
				t.Fatal(err)
			}
			if err := f.core.deliverLifecycleComputation(t.Context()); err != nil {
				t.Fatal(err)
			}
			var status, code, invocation string
			var deferred bool
			if err := db.QueryRow(`SELECT status,failure_code,invocation_id,retry_at>UTC_TIMESTAMP(6) FROM af_data_lifecycle_computations WHERE id=?`, id).Scan(&status, &code, &invocation, &deferred); err != nil {
				t.Fatal(err)
			}
			expectedCode := ""
			if tc.expired {
				state, expectedCode = "failed", "delivery_expired"
			}
			if status != state || invocation != confirmedID || code != expectedCode || !tc.expired && !deferred {
				t.Fatalf("unconfirmed receipt changed the delivery: %q %q %q deferred=%t", status, code, invocation, deferred)
			}
		})
	}
}

func TestMySQLSlowLifecycleDeliveryYieldsToNextTenant(t *testing.T) {
	f := newMutationFixture(t)
	db := f.engine.DB()
	slow, next := c.NewID(), c.NewID()
	for _, row := range []struct{ id, tenant, due string }{{slow, f.p.TenantID, "2000-01-01"}, {next, c.NewID(), "2000-01-02"}} {
		f.addLifecycleTestEvent(t, row.id, row.tenant, string(mustMutationJSON(t, c.RecordTransitionEvent{RunID: row.id})))
		if _, err := db.Exec(`INSERT INTO af_data_lifecycle_computations (id,fingerprint,expires_at,retry_at,status)
			VALUES (?,'',UTC_TIMESTAMP(6)+INTERVAL 15 MINUTE,?,'pending')`, row.id, row.due); err != nil {
			t.Fatal(err)
		}
	}
	delivered := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var delivery c.LifecycleComputeDelivery
		if err := json.NewDecoder(r.Body).Decode(&delivery); err != nil {
			t.Error(err)
			return
		}
		if delivery.Event.RunID == slow {
			<-r.Context().Done()
			return
		}
		if delivery.Event.RunID != next {
			t.Error("unexpected lifecycle delivery")
			return
		}
		writeJSON(w, 200, c.LifecycleComputeStatus{InvocationID: next, Status: "succeeded"})
		delivered <- struct{}{}
	}))
	defer server.Close()
	f.core.cfg.ExecutionURL = server.URL
	ctx, stop := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		f.core.deliverLifecycleComputations(ctx)
	}()
	defer func() { stop(); <-stopped }()
	select {
	case <-delivered:
	case <-time.After(16 * time.Second):
		t.Fatal("slow delivery did not yield to the next tenant after timeout")
	}
	var deferred bool
	if err := db.QueryRow(`SELECT status='pending' AND retry_at>UTC_TIMESTAMP(6) FROM af_data_lifecycle_computations WHERE id=?`, slow).Scan(&deferred); err != nil || !deferred {
		t.Fatalf("timed out request did not persist its backoff: %v", err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		var status, invocation string
		if err := db.QueryRow("SELECT status,invocation_id FROM af_data_lifecycle_computations WHERE id=?", next).Scan(&status, &invocation); err != nil {
			t.Fatal(err)
		}
		if status == "succeeded" && invocation == next {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("next tenant's delivery did not complete: %s", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMySQLLifecycleComputeWorkerCancelAndRestart(t *testing.T) {
	f := newMutationFixture(t)
	db := f.engine.DB()
	id := c.NewID()
	f.addLifecycleTestEvent(t, id, f.p.TenantID, string(mustMutationJSON(t, c.RecordTransitionEvent{RunID: id})))
	if _, err := db.Exec(`INSERT INTO af_data_lifecycle_computations (id,fingerprint,expires_at,retry_at,status)
		VALUES (?,'',UTC_TIMESTAMP(6)+INTERVAL 15 MINUTE,'2000-01-01','pending')`, id); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var delivery c.LifecycleComputeDelivery
		if json.NewDecoder(r.Body).Decode(&delivery) != nil || delivery.Event.RunID != id {
			t.Error("worker delivered a different event after restart")
			return
		}
		if attempts.Add(1) == 1 {
			started <- struct{}{}
			<-r.Context().Done()
			return
		}
		writeJSON(w, 200, c.LifecycleComputeStatus{InvocationID: id, Status: "succeeded"})
	}))
	defer server.Close()
	cfg := f.core.cfg
	cfg.ExecutionURL, cfg.ServiceToken = server.URL, strings.Repeat("x", 32)
	start := func() func() {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			RunLifecycleComputeWorker(ctx, cfg)
		}()
		return func() {
			cancel()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("worker did not stop with an in-flight request")
			}
		}
	}
	stop := start()
	select {
	case <-started:
		stop()
	case <-time.After(5 * time.Second):
		stop()
		t.Fatal("worker never reached Execution")
	}
	var pending bool
	if err := db.QueryRow("SELECT status='pending' AND invocation_id='' AND retry_at<=UTC_TIMESTAMP(6) FROM af_data_lifecycle_computations WHERE id=?", id).Scan(&pending); err != nil || !pending {
		t.Fatalf("cancellation changed unacknowledged delivery: %v", err)
	}
	stop = start()
	defer stop()
	for deadline := time.Now().Add(5 * time.Second); ; {
		var complete bool
		if err := db.QueryRow("SELECT status='succeeded' AND invocation_id=id FROM af_data_lifecycle_computations WHERE id=?", id).Scan(&complete); err != nil {
			t.Fatal(err)
		}
		if complete && attempts.Load() == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("restarted worker did not acknowledge the original event exactly once")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
