package data

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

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
		if _, err := db.Exec(`INSERT INTO af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload)
			VALUES (?,?,?,?,'record.lifecycle.transitioned',?)`, event.id, event.tenant, c.NewID(), c.NewID(), event.payload); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := db.Exec("DELETE FROM af_data_outbox WHERE id=?", event.id); err != nil {
				t.Error(err)
			}
		})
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
