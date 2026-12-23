package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLLifecycleComputeDelivery(t *testing.T) {
	testLifecycleComputeDelivery(t, "mysql")
}

func TestPostgreSQLLifecycleComputeDelivery(t *testing.T) {
	testLifecycleComputeDelivery(t, "postgresql")
}

func testLifecycleComputeDelivery(t *testing.T, driver string) {
	// Even a single manual delivery selects from every tenant's queue.
	if os.Getenv("DATA_TEST_LIFECYCLE_WORKER") != "1" {
		t.Skip("requires DATA_TEST_LIFECYCLE_WORKER=1 and a dedicated disposable database")
	}
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_MANAGED_TEST_DSN")
	db := engine.DB()
	bind := func(query string) string { return sourceBind(driver, query) }
	now := managedNow(driver == "postgresql")
	var active bool
	const occupied = `SELECT EXISTS(SELECT 1 FROM af_data_lifecycle_computations WHERE status IN ('pending','queued','running'))`
	if err := db.QueryRowContext(t.Context(), occupied).Scan(&active); err != nil || active {
		t.Fatal("lifecycle delivery requires an isolated queue without active tasks")
	}

	type task struct {
		id, tenant, kind, payload string
		request                   c.LifecycleComputeDelivery
	}
	newTask := func(tenant string) task {
		id := c.NewID()
		return task{id: id, tenant: tenant, kind: c.LifecycleTransitioned, request: c.LifecycleComputeDelivery{
			SchemaID: c.NewID(), SessionFingerprint: sessionFingerprint(c.NewID()),
			ExpiresAt: time.Now().UTC().Add(15 * time.Minute).Truncate(time.Microsecond),
			Event: c.RecordTransitionEvent{
				RunID: id, ActorID: c.NewID(), TransitionID: c.NewID(), FromStageID: c.NewID(), ToStageID: c.NewID(),
				ComputeFunctionID: c.NewID(), ComputeInputs: map[string]string{c.NewID(): c.NewID()},
			},
		}}
	}
	past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	enqueue := func(t *testing.T, job task, order int) {
		t.Helper()
		payload := job.payload
		if payload == "" {
			payload = string(mustMutationJSON(t, job.request.Event))
		}
		// Set explicit due times so ordering and expiry need no worker ticks.
		err := engine.WithTx(t.Context(), func(tx *sql.Tx) error {
			const event = `INSERT INTO af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload) VALUES (?,?,?,?,?,?)`
			if _, err := tx.ExecContext(t.Context(), bind(event), job.id, job.tenant, job.request.SchemaID, c.NewID(), job.kind, payload); err != nil {
				return err
			}
			const queue = `INSERT INTO af_data_lifecycle_computations (id,fingerprint,expires_at,retry_at,status,retry_generation)
				VALUES (?,?,?,?,'pending',?)`
			_, err := tx.ExecContext(t.Context(), bind(queue), job.id, job.request.SessionFingerprint,
				job.request.ExpiresAt, past.Add(time.Duration(order)*time.Minute), job.request.Retry)
			return err
		})
		if err != nil {
			t.Fatalf("enqueue lifecycle delivery: %T", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// Both schemas cascade the outbox deletion to its computation.
			if _, err := db.ExecContext(ctx, bind("DELETE FROM af_data_outbox WHERE id=? AND tenant_id=?"), job.id, job.tenant); err != nil {
				t.Errorf("clean up lifecycle delivery: %T", err)
			}
		})
	}
	reschedule := func(t *testing.T, job task) {
		t.Helper()
		const update = "UPDATE af_data_lifecycle_computations SET retry_at=?,expires_at=? WHERE id=?"
		result, err := db.ExecContext(t.Context(), bind(update), past, job.request.ExpiresAt, job.id)
		if err != nil {
			t.Fatalf("reschedule lifecycle delivery: %T", err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatal("expected to reschedule only the test computation")
		}
	}
	deliver := func(t *testing.T, expected *task, status int, receipt any) {
		t.Helper()
		token := c.NewID()
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if expected == nil {
				t.Error("invalid outbox event reached Execution")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.Method != http.MethodPost || r.URL.RequestURI() != "/internal/lifecycle-computations" ||
				r.Header.Get("X-Tenant-ID") != expected.tenant || r.Header.Get("Authorization") != "Bearer "+token ||
				r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Cookie") != "" {
				t.Error("wrong Execution endpoint, tenant or service headers")
			}
			want := expected.request
			var got c.LifecycleComputeDelivery
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if decoder.Decode(&got) != nil || decoder.Decode(new(any)) != io.EOF ||
				!reflect.DeepEqual(got.Event, want.Event) || got.SchemaID != want.SchemaID || got.Retry != want.Retry ||
				!got.ExpiresAt.Equal(want.ExpiresAt) || got.SessionFingerprint != want.SessionFingerprint {
				t.Error("Execution did not receive the original event, bindings and admission metadata")
			}
			writeJSON(w, status, receipt)
		}))
		defer server.Close()
		h := newDataHandler(Config{Engine: engine, ServiceToken: token, ExecutionURL: server.URL, HTTPClient: server.Client()})
		if err := h.deliverLifecycleComputation(t.Context()); err != nil {
			t.Fatalf("manual lifecycle delivery: %T, SQL state %s", err, postgresErrorCode(err))
		}
		if expected == nil && calls.Load() != 0 || expected != nil && calls.Load() != 1 {
			t.Fatalf("unexpected Execution request count: %d", calls.Load())
		}
	}
	check := func(t *testing.T, job task, want c.LifecycleComputeStatus, revision int, delayed bool) {
		t.Helper()
		query := `SELECT q.status,q.invocation_id,q.failure_code,q.revision,q.retry_generation,q.fingerprint,q.expires_at,q.retry_at>` + now + `
			FROM af_data_lifecycle_computations q JOIN af_data_outbox o ON o.id=q.id
			WHERE q.id=? AND o.tenant_id=? AND o.schema_id=? AND o.event_type=?`
		var got c.LifecycleComputeStatus
		var rev, generation int
		var fingerprint string
		var expires time.Time
		var deferred bool
		err := db.QueryRowContext(t.Context(), bind(query), job.id, job.tenant, job.request.SchemaID, job.kind).
			Scan(&got.Status, &got.InvocationID, &got.FailureCode, &rev, &generation, &fingerprint, &expires, &deferred)
		if err != nil {
			t.Fatalf("read lifecycle delivery for original tenant and schema: %T", err)
		}
		if got != want || rev != revision || generation != job.request.Retry || !expires.Equal(job.request.ExpiresAt) {
			t.Fatalf("unexpected lifecycle state or revision: status=%q code=%q revision=%d generation=%d", got.Status, got.FailureCode, rev, generation)
		}
		expectedFingerprint := job.request.SessionFingerprint
		if want.Status == "succeeded" {
			expectedFingerprint = ""
		}
		if fingerprint != expectedFingerprint {
			t.Fatalf("incorrect fingerprint retention in state %q", got.Status)
		}
		if (want.Status == "pending" || want.Status == "queued" || want.Status == "running") && delayed != deferred {
			t.Fatalf("unexpected retry eligibility for %q: deferred=%t", want.Status, deferred)
		}
	}

	t.Run("InvalidEventsDoNotBlockOtherTenant", func(t *testing.T) {
		tenant := c.NewID()
		healthy := newTask(c.NewID())
		damaged, badField := newTask(tenant), newTask(tenant)
		wrongType, wrongRun := newTask(tenant), newTask(tenant)
		damaged.payload = `{"runId":`
		badField.payload = `{"runId":"` + badField.id + `","computeFunctionId":[]}`
		wrongType.kind, wrongType.request.Event.EventType = c.LifecycleCreated, c.LifecycleUpdated
		wrongRun.request.Event = healthy.request.Event
		bad := []task{damaged, badField, wrongType, wrongRun}
		for i, job := range bad {
			enqueue(t, job, i)
		}
		enqueue(t, healthy, len(bad))
		for _, job := range bad {
			deliver(t, nil, 0, nil)
			check(t, job, c.LifecycleComputeStatus{Status: "failed", FailureCode: invalidLifecycleEvent}, 1, false)
			check(t, healthy, c.LifecycleComputeStatus{Status: "pending"}, 0, false)
		}
		success := c.LifecycleComputeStatus{Status: "succeeded", InvocationID: healthy.id}
		deliver(t, &healthy, http.StatusOK, success)
		check(t, healthy, success, 1, false)
	})

	t.Run("UnconfirmedReceipt", func(t *testing.T) {
		job := newTask(c.NewID())
		enqueue(t, job, 0)
		deliver(t, &job, http.StatusOK, c.LifecycleComputeStatus{Status: "succeeded", InvocationID: c.NewID()})
		check(t, job, c.LifecycleComputeStatus{Status: "pending"}, 0, true)
		reschedule(t, job)
		queued := c.LifecycleComputeStatus{Status: "queued", InvocationID: job.id}
		deliver(t, &job, http.StatusOK, queued)
		check(t, job, queued, 1, true)
		reschedule(t, job)
		deliver(t, &job, http.StatusOK, c.LifecycleComputeStatus{Status: "unknown", InvocationID: job.id})
		check(t, job, queued, 1, true)
	})

	t.Run("DeliveryExpired", func(t *testing.T) {
		job := newTask(c.NewID())
		enqueue(t, job, 0)
		running := c.LifecycleComputeStatus{Status: "running", InvocationID: job.id}
		deliver(t, &job, http.StatusOK, running)
		check(t, job, running, 1, true)
		// A previously accepted job can still report a result during the grace period.
		job.request.ExpiresAt = time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Microsecond)
		reschedule(t, job)
		deliver(t, &job, http.StatusServiceUnavailable, c.Error{Code: "async_unavailable"})
		check(t, job, running, 1, true)
		job.request.ExpiresAt = job.request.ExpiresAt.Add(-time.Hour)
		reschedule(t, job)
		deliver(t, &job, http.StatusServiceUnavailable, c.Error{Code: "async_unavailable"})
		check(t, job, c.LifecycleComputeStatus{Status: "failed", InvocationID: job.id, FailureCode: "delivery_expired"}, 2, false)
	})

	t.Run("QueuedRunningSucceeded", func(t *testing.T) {
		job := newTask(c.NewID())
		job.request.Retry = 2
		event := &job.request.Event
		job.kind, event.EventType = c.LifecycleLinkCreated, c.LifecycleLinkCreated
		event.LinkID, event.TransitionID, event.FromStageID = c.NewID(), "", event.ToStageID
		enqueue(t, job, 0)
		for i, status := range []string{"queued", "running", "succeeded"} {
			if i > 0 {
				reschedule(t, job)
			}
			receipt := c.LifecycleComputeStatus{Status: status, InvocationID: job.id}
			deliver(t, &job, http.StatusOK, receipt)
			check(t, job, receipt, i+1, status != "succeeded")
		}
	})

	t.Run("InvalidFailureCodes", func(t *testing.T) {
		job := newTask(c.NewID())
		enqueue(t, job, 0)
		deliver(t, &job, http.StatusOK, c.LifecycleComputeStatus{Status: "failed", InvocationID: job.id, FailureCode: "bad\x00code"})
		check(t, job, c.LifecycleComputeStatus{Status: "pending"}, 0, true)
		reschedule(t, job)
		deliver(t, &job, http.StatusForbidden, c.Error{Code: "bad\x00code"})
		check(t, job, c.LifecycleComputeStatus{Status: "pending"}, 0, true)
	})

	t.Run("FailureRetainsFingerprint", func(t *testing.T) {
		job := newTask(c.NewID())
		enqueue(t, job, 0)
		failed := c.LifecycleComputeStatus{Status: "failed", InvocationID: job.id, FailureCode: "execution_failed"}
		deliver(t, &job, http.StatusOK, failed)
		check(t, job, failed, 1, false)
	})

	t.Run("AdmissionRejected", func(t *testing.T) {
		job := newTask(c.NewID())
		enqueue(t, job, 0)
		deliver(t, &job, http.StatusForbidden, c.Error{Code: "forbidden"})
		check(t, job, c.LifecycleComputeStatus{Status: "failed", FailureCode: "forbidden"}, 1, false)
	})
}
