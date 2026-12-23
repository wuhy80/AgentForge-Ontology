package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func TestMySQLLifecycleComputeWorker(t *testing.T) {
	testLifecycleComputeWorker(t, "mysql")
}

func TestPostgreSQLLifecycleComputeWorker(t *testing.T) {
	testLifecycleComputeWorker(t, "postgresql")
}

func testLifecycleComputeWorker(t *testing.T, driver string) {
	// The worker has no tenant filter. A DSN alone must not opt a database in.
	if os.Getenv("DATA_TEST_LIFECYCLE_WORKER") != "1" {
		t.Skip("requires DATA_TEST_LIFECYCLE_WORKER=1 and a dedicated disposable database")
	}
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_MANAGED_TEST_DSN")

	t.Run("CancelAndRestart", func(t *testing.T) {
		f := newLifecycleWorkerFixture(t, engine)
		job := f.enqueue("pending", time.Minute)
		before := f.state(job)
		stop := f.start()
		inflight := f.receive(job)
		stop()
		inflight.waitCanceled(t, 3*time.Second)
		if f.state(job) != before {
			t.Fatal("cancellation acknowledged or rescheduled the unconfirmed event")
		}

		f.start()
		f.receive(job).respond(t, "succeeded")
		f.waitSuccess(job, before.revision+1)
	})

	t.Run("SlowDeliveryYieldsToNextTenant", func(t *testing.T) {
		f := newLifecycleWorkerFixture(t, engine)
		slow := f.enqueue("pending", 2*time.Minute)
		next := f.enqueue("pending", time.Minute)
		before := f.state(slow)
		f.start()
		// Leave the first HTTP request unanswered through the production
		// attempt deadline. The worker must still persist its retry delay.
		f.receive(slow).waitCanceled(t, 15*time.Second)
		healthy := f.receive(next)
		after := f.state(slow)
		if !after.retryAt.After(f.now()) {
			t.Fatal("slow delivery was not deferred on the database clock")
		}
		before.retryAt = after.retryAt
		if after != before {
			t.Fatal("a timeout changed more than the slow delivery's retry time")
		}
		healthy.respond(t, "succeeded")
		f.waitSuccess(next, 1)
	})

	t.Run("LateReceiptRevision", func(t *testing.T) {
		f := newLifecycleWorkerFixture(t, engine)
		job := f.enqueue("queued", time.Minute)
		before := f.state(job)
		stopFirst := f.start()
		late := f.receive(job)
		stopSecond := f.start()
		f.receive(job).respond(t, "succeeded")
		winner := f.waitSuccess(job, before.revision+1)
		stopSecond()

		// Only the first loop can pick up this marker. Seeing it proves the
		// late receipt has finished its database update before we assert.
		marker := f.enqueue("pending", 2*time.Minute)
		late.respond(t, "running")
		f.receive(marker)
		stopFirst()
		if f.state(job) != winner {
			t.Fatal("late running receipt overwrote the committed success or advanced its revision")
		}
	})
}

type lifecycleWorkerJob struct {
	tenant   string
	delivery c.LifecycleComputeDelivery
}

type lifecycleWorkerCall struct {
	lifecycleWorkerJob
	reply chan string
	done  <-chan struct{}
}

func (call lifecycleWorkerCall) respond(t *testing.T, status string) {
	t.Helper()
	select {
	case call.reply <- status:
	case <-call.done:
		t.Fatal("delivery canceled before Execution could reply")
	case <-time.After(3 * time.Second):
		t.Fatal("Execution did not accept the test receipt")
	}
}

func (call lifecycleWorkerCall) waitCanceled(t *testing.T, timeout time.Duration) {
	t.Helper()
	select {
	case <-call.done:
	case <-time.After(timeout):
		t.Fatal("Execution request was not canceled")
	}
}

type lifecycleWorkerFixture struct {
	t     *testing.T
	h     *handler
	calls chan lifecycleWorkerCall
	ids   []string
}

func newLifecycleWorkerFixture(t *testing.T, engine *storage.Engine) *lifecycleWorkerFixture {
	t.Helper()
	var occupied bool
	const active = "SELECT EXISTS(SELECT 1 FROM af_data_lifecycle_computations WHERE status IN ('pending','queued','running'))"
	if err := engine.DB().QueryRowContext(t.Context(), active).Scan(&occupied); err != nil || occupied {
		t.Fatal("refusing to start a global worker with other active lifecycle computations")
	}
	f := &lifecycleWorkerFixture{t: t, calls: make(chan lifecycleWorkerCall)}
	token := c.NewID()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := lifecycleWorkerCall{reply: make(chan string), done: r.Context().Done()}
		call.tenant = r.Header.Get("X-Tenant-ID")
		if r.Method != http.MethodPost || r.URL.Path != "/internal/lifecycle-computations" ||
			r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Content-Type") != "application/json" ||
			json.NewDecoder(r.Body).Decode(&call.delivery) != nil {
			t.Error("invalid lifecycle delivery request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case f.calls <- call:
		case <-call.done:
			return
		case <-t.Context().Done():
			return
		}
		select {
		case status := <-call.reply:
			writeJSON(w, http.StatusOK, c.LifecycleComputeStatus{InvocationID: call.delivery.Event.RunID, Status: status})
		case <-call.done:
		case <-t.Context().Done():
		}
	}))
	f.h = newDataHandler(Config{Engine: engine, ExecutionURL: server.URL, ServiceToken: token, HTTPClient: server.Client()})
	// Worker cleanups run first, including on an assertion failure. Both
	// platforms cascade deletion of an outbox ID to its computation.
	t.Cleanup(func() {
		server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stmt := f.h.platformBind("DELETE FROM af_data_outbox WHERE id=?")
		for _, id := range f.ids {
			if _, err := engine.DB().ExecContext(ctx, stmt, id); err != nil {
				t.Errorf("clean up lifecycle worker event: %T", err)
			}
		}
	})
	return f
}

func (f *lifecycleWorkerFixture) now() time.Time {
	f.t.Helper()
	var now time.Time
	if err := f.h.cfg.Engine.DB().QueryRowContext(f.t.Context(), "SELECT "+f.h.platformNow()).Scan(&now); err != nil {
		f.t.Fatalf("read lifecycle worker clock: %T", err)
	}
	return now.UTC()
}

func (f *lifecycleWorkerFixture) enqueue(status string, overdue time.Duration) lifecycleWorkerJob {
	t, ctx := f.t, f.t.Context()
	t.Helper()
	now, id := f.now(), c.NewID()
	event := c.RecordTransitionEvent{
		RunID: id, EventType: c.LifecycleTransitioned, TransitionID: c.NewID(), ActorID: c.NewID(),
		FromStageID: c.NewID(), ToStageID: c.NewID(), ComputeFunctionID: c.NewID(),
	}
	job := lifecycleWorkerJob{tenant: c.NewID(), delivery: c.LifecycleComputeDelivery{
		Event: event, SchemaID: c.NewID(), SessionFingerprint: sessionFingerprint(c.NewID()), ExpiresAt: now.Add(10 * time.Minute),
	}}
	var invocation string
	var revision int
	if status == "queued" {
		invocation, revision = id, 1
	}
	payload := string(mustMutationJSON(t, event))
	err := f.h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		outbox := f.h.platformBind(`INSERT INTO af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload)
			VALUES (?,?,?,?,?,?)`)
		if _, err := tx.ExecContext(ctx, outbox, id, job.tenant, job.delivery.SchemaID, c.NewID(), event.EventType, payload); err != nil {
			return err
		}
		queue := f.h.platformBind(`INSERT INTO af_data_lifecycle_computations
			(id,fingerprint,expires_at,retry_at,status,invocation_id,revision) VALUES (?,?,?,?,?,?,?)`)
		_, err := tx.ExecContext(ctx, queue, id, job.delivery.SessionFingerprint, job.delivery.ExpiresAt, now.Add(-overdue), status, invocation, revision)
		return err
	})
	if err != nil {
		t.Fatalf("enqueue lifecycle worker event: %T", err)
	}
	f.ids = append(f.ids, id)
	return job
}

func (f *lifecycleWorkerFixture) start() func() {
	f.t.Helper()
	ctx, cancel := context.WithCancel(f.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunLifecycleComputeWorker(ctx, f.h.cfg)
	}()
	stop := func() {
		f.t.Helper()
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			f.t.Fatal("lifecycle compute worker did not stop promptly")
		}
	}
	f.t.Cleanup(stop)
	return stop
}

func (f *lifecycleWorkerFixture) receive(want lifecycleWorkerJob) lifecycleWorkerCall {
	f.t.Helper()
	select {
	case call := <-f.calls:
		got := call.delivery
		if call.tenant != want.tenant || got.SchemaID != want.delivery.SchemaID || !reflect.DeepEqual(got.Event, want.delivery.Event) ||
			got.SessionFingerprint != want.delivery.SessionFingerprint || !got.ExpiresAt.Equal(want.delivery.ExpiresAt) || got.Retry != want.delivery.Retry {
			f.t.Fatal("worker changed the tenant, event or session binding")
		}
		return call
	case <-time.After(5 * time.Second):
		f.t.Fatal("worker did not reach Execution")
		return lifecycleWorkerCall{}
	}
}

type lifecycleWorkerState struct {
	status, invocation, failure, fingerprint string
	revision, generation                     int
	retryAt                                  time.Time
}

func (f *lifecycleWorkerFixture) state(job lifecycleWorkerJob) lifecycleWorkerState {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 3*time.Second)
	defer cancel()
	query := f.h.platformBind(`SELECT status,invocation_id,failure_code,fingerprint,revision,retry_generation,retry_at
		FROM af_data_lifecycle_computations WHERE id=?`)
	var s lifecycleWorkerState
	if err := f.h.cfg.Engine.DB().QueryRowContext(ctx, query, job.delivery.Event.RunID).
		Scan(&s.status, &s.invocation, &s.failure, &s.fingerprint, &s.revision, &s.generation, &s.retryAt); err != nil {
		f.t.Fatalf("read lifecycle worker state: %T", err)
	}
	s.retryAt = s.retryAt.UTC()
	return s
}

func (f *lifecycleWorkerFixture) waitSuccess(job lifecycleWorkerJob, revision int) lifecycleWorkerState {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 5*time.Second)
	defer cancel()
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()
	for {
		s := f.state(job)
		if s.status == "succeeded" {
			if s.invocation != job.delivery.Event.RunID || s.failure != "" || s.fingerprint != "" ||
				s.revision != revision || s.generation != job.delivery.Retry {
				f.t.Fatal("success did not persist the expected invocation, revision or session cleanup")
			}
			return s
		}
		select {
		case <-ctx.Done():
			f.t.Fatalf("lifecycle receipt not committed, status %q, revision %d", s.status, s.revision)
		case <-poll.C:
		}
	}
}
