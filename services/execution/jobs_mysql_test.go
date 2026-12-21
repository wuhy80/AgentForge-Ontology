package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

type jobTestAuthority struct {
	*testAuthority
	tenant      string
	unavailable *atomic.Bool
}

type observedJobStore struct {
	jobStore
	ready chan struct{}
}

type scheduleAdmissionReader struct {
	MetadataReader
	entered chan bool
	resume  chan struct{}
}

func (m scheduleAdmissionReader) Current(ctx context.Context, tenant, id string) (c.CurrentDefinition, error) {
	locked, _ := ctx.Value(callableAdmissionKey{}).(bool)
	select {
	case m.entered <- locked:
	case <-ctx.Done():
		return c.CurrentDefinition{}, ctx.Err()
	}
	select {
	case <-m.resume:
		return m.MetadataReader.Current(ctx, tenant, id)
	case <-ctx.Done():
		return c.CurrentDefinition{}, ctx.Err()
	}
}

type jobAdmissionFixtureStore struct {
	*SQLStore
	beforeAdmit func()
}

func (s jobAdmissionFixtureStore) admitJob(ctx context.Context, record Record) (bool, error) {
	if record.RequestKey == "late-definition-job" {
		s.beforeAdmit()
	}
	return s.SQLStore.admitJob(ctx, record)
}

func (s observedJobStore) hasReadyJob(ctx context.Context) (bool, error) {
	ready, err := s.jobStore.hasReadyJob(ctx)
	if ready && err == nil {
		select {
		case s.ready <- struct{}{}:
		default:
		}
	}
	return ready, err
}

func (a jobTestAuthority) CheckSession(ctx context.Context, check c.SessionCheck) (c.Session, error) {
	if check.SessionFingerprint != "" && a.unavailable.Load() {
		return c.Session{}, &platform.AccessError{Status: 503}
	}
	session, err := a.testAuthority.CheckSession(ctx, check)
	if check.SessionFingerprint != "" && check.SessionFingerprint != sourceDigest(strings.Repeat("s", 64)) {
		return c.Session{}, errors.New("wrong session fingerprint")
	}
	session.User.TenantID = a.tenant
	return session, err
}

func TestMySQLJobLifecycle(t *testing.T) {
	testJobLifecycle(t, "mysql")
}

func TestPostgreSQLJobLifecycle(t *testing.T) {
	testJobLifecycle(t, "postgresql")
}

func testJobLifecycle(t *testing.T, driver string) {
	t.Helper()
	store := testExecutionStore(t, driver)
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	f := newFixture()
	tenant := "jobs-" + c.NewID()
	defer func() {
		_, _ = store.DB.Exec(store.bind("DELETE FROM af_execution_invocations WHERE tenant_id=?"), tenant)
		_, _ = store.DB.Exec(store.bind("DELETE FROM af_execution_job_admissions WHERE tenant_id=?"), tenant)
	}()
	f.fn.TenantID = tenant
	f.meta.set(f.fn)
	var unavailable atomic.Bool
	auth := jobTestAuthority{testAuthority: f.auth, tenant: tenant, unavailable: &unavailable}
	// A stopped initial worker allows deterministic testing of enqueue and
	// lease expiry before the replacement worker begins.
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	admission := jobAdmissionFixtureStore{SQLStore: store, beforeAdmit: func() {
		f.meta.mu.Lock()
		defer f.meta.mu.Unlock()
		delete(f.meta.definitions, tenant+":"+f.fn.ID)
	}}
	cfg := Config{WorkerContext: stopped, Store: admission, Metadata: f.meta, Authorizer: auth, SessionChecker: auth, Runner: f.runner, MaxConcurrent: 2}
	app := NewHandler(cfg)
	call := func(method, path, key, body, requestTenant string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://workbench.test"+path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: strings.Repeat("s", 64)})
		r.Header.Set("Origin", "http://workbench.test")
		r.Header.Set("X-CSRF-Token", strings.Repeat("c", 64))
		r.Header.Set("Idempotency-Key", key)
		r = r.WithContext(platform.WithPrincipal(r.Context(), c.Principal{TenantID: requestTenant, Subject: "user", ExpiresAt: time.Now().Add(time.Hour).Unix()}))
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		return w
	}
	const collection = "/execution/invocations"
	t.Run("CleanupPendingOnlyLeasesExistingCommit", func(t *testing.T) {
		write, _, runner := dataFixture()
		action := c.Definition{ID: c.NewID(), TenantID: tenant, Kind: c.KindAction, Action: write.fn.Function}
		at := time.Now().UTC()
		job := Record{TenantID: tenant, SubjectID: "user", RequestKey: c.NewID(), Root: action, Implementation: action,
			DeadlineAt: at, Job: &jobAdmission{ExpiresAt: at.Add(time.Minute)},
			Invocation: c.Invocation{ID: c.NewID(), Status: "queued", CreatedAt: at.Format(jobTimeLayout)}}
		if inserted, err := store.admitJob(ctx, job); err != nil || !inserted {
			t.Fatalf("admit write job: inserted=%v err=%v", inserted, err)
		}
		defer func() {
			if _, err := store.DB.Exec(store.bind("DELETE FROM af_execution_invocations WHERE tenant_id=? AND id=?"), tenant, job.Invocation.ID); err != nil {
				t.Error(err)
			}
		}()
		blocked := &handler{jobs: store, cfg: Config{Runner: &DockerRunner{pending: map[string]bool{"local": true}}}}
		assertUnclaimed := func(status string) {
			t.Helper()
			if _, err := blocked.leaseWorkerJob(ctx); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("cleanup pending took %s lease: %v", status, err)
			}
		}
		expire := func() {
			t.Helper()
			if _, err := store.DB.ExecContext(ctx, store.bind("UPDATE af_execution_invocations SET deadline_at=UTC_TIMESTAMP(6) WHERE tenant_id=? AND id=?"), tenant, job.Invocation.ID); err != nil {
				t.Fatal(err)
			}
		}
		assertUnclaimed("queued")
		for attempt := 1; attempt <= 2; attempt++ {
			claimed, err := store.leaseJob(ctx)
			if err != nil || claimed.Invocation.ID != job.Invocation.ID || claimed.Invocation.Attempt != attempt {
				t.Fatalf("healthy lease %d: %v", attempt, err)
			}
			if attempt == 1 {
				expire()
				assertUnclaimed("job_running")
				continue
			}
			if err := prepareJobPlan(&claimed, runner.result); err != nil {
				t.Fatal(err)
			}
			if saved, err := store.prepareWriteJob(ctx, claimed); err != nil || !saved {
				t.Fatalf("save plan: %v %v", saved, err)
			}
		}
		assertUnclaimed("active committing")
		expire()
		commit, err := blocked.leaseWorkerJob(ctx)
		if err != nil || commit.Invocation.ID != job.Invocation.ID || commit.Invocation.Status != "committing" || commit.Invocation.Attempt != 2 || commit.Transaction == nil {
			t.Fatalf("existing commit not resumable: %v", err)
		}
		assertUnclaimed("renewed committing")
	})
	t.Run("WritePlanRequiresActiveLease", func(t *testing.T) {
		write, _, runner := dataFixture()
		action := c.Definition{ID: c.NewID(), TenantID: tenant, Kind: c.KindAction, Action: write.fn.Function}
		at := time.Now().UTC()
		job := Record{TenantID: tenant, SubjectID: "user", RequestKey: c.NewID(), Root: action, Implementation: action,
			DeadlineAt: at, Job: &jobAdmission{ExpiresAt: at.Add(time.Minute)},
			Invocation: c.Invocation{ID: c.NewID(), Status: "queued", CreatedAt: at.Format(jobTimeLayout)}}
		if inserted, err := store.admitJob(ctx, job); err != nil || !inserted {
			t.Fatalf("admit write job: inserted=%v err=%v", inserted, err)
		}
		t.Cleanup(func() {
			if _, err := store.DB.Exec(store.bind("DELETE FROM af_execution_invocations WHERE tenant_id=? AND id=?"), tenant, job.Invocation.ID); err != nil {
				t.Error(err)
			}
		})
		claim := func(attempt int) Record {
			t.Helper()
			record, err := store.leaseJob(ctx)
			if err != nil || record.Invocation.ID != job.Invocation.ID || record.Invocation.Attempt != attempt {
				t.Fatalf("lease attempt %d: %v", attempt, err)
			}
			if err := prepareJobPlan(&record, runner.result); err != nil {
				t.Fatal(err)
			}
			return record
		}
		assertRejected := func(record Record) {
			t.Helper()
			if saved, err := store.prepareWriteJob(ctx, record); err != nil || saved {
				t.Fatalf("obsolete attempt prepared a write plan: saved=%v err=%v", saved, err)
			}
		}
		first := claim(1)
		if _, err := store.DB.ExecContext(ctx, store.bind("UPDATE af_execution_invocations SET deadline_at=UTC_TIMESTAMP(6) WHERE tenant_id=? AND id=?"), tenant, job.Invocation.ID); err != nil {
			t.Fatal(err)
		}
		assertRejected(first)
		second := claim(2)
		assertRejected(first)
		if _, err := store.cancelJob(ctx, tenant, job.SubjectID, job.Invocation.ID); err != nil {
			t.Fatal(err)
		}
		assertRejected(second)
		persisted, err := store.FindID(ctx, tenant, job.SubjectID, job.Invocation.ID)
		if err != nil || persisted.Invocation.Status != "canceled" || persisted.Transaction != nil {
			t.Fatalf("canceled write job retained a stale plan: %v", err)
		}
	})
	t.Run("LifecycleRetryKeepsFirstClaim", func(t *testing.T) {
		now := time.Now().UTC()
		original := now.Add(-time.Minute).Format(time.RFC3339Nano)
		for _, tc := range []struct {
			name       string
			generation int
			attempt    int
			first      string
			expectNew  bool
		}{
			{name: "previously claimed", attempt: 1, first: original},
			{name: "canceled before first lease", expectNew: true},
			{name: "legacy claimed", attempt: 1},
			{name: "legacy retry with unknown history", generation: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				created := now.Add(-2 * time.Minute).Format(jobTimeLayout)
				record := Record{TenantID: tenant, SubjectID: "user", RequestKey: c.NewID(), DeadlineAt: now,
					Job:        &jobAdmission{Lifecycle: &lifecycleJob{Retry: tc.generation}},
					Invocation: c.Invocation{ID: c.NewID(), Status: "canceled", CreatedAt: created, FirstClaimedAt: tc.first, Attempt: tc.attempt}}
				if inserted, err := store.claimRecord(ctx, store.DB, record); err != nil || !inserted {
					t.Fatalf("create previous generation: inserted=%v err=%v", inserted, err)
				}
				record.Job.Lifecycle.Retry++
				record.Invocation = c.Invocation{ID: record.Invocation.ID, Status: "queued"}
				if err := store.retryLifecycleJob(ctx, record); err != nil {
					t.Fatal(err)
				}
				job, err := store.leaseJob(ctx)
				if err != nil || job.Invocation.ID != record.Invocation.ID || job.Invocation.CreatedAt != created {
					t.Fatalf("lease retried generation: %v", err)
				}
				first := job.Invocation.FirstClaimedAt
				if tc.expectNew {
					if stamp, err := time.Parse(time.RFC3339Nano, first); err != nil || stamp.Before(now) {
						t.Fatal("missing first claim after pre-lease cancellation")
					}
				} else if first != tc.first {
					t.Fatal("retry replaced the original first claim")
				}
				if _, err := store.cancelJob(ctx, tenant, "user", job.Invocation.ID); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
	t.Run("ScheduleLifecycleAdmission", func(t *testing.T) {
		// Earlier jobs may have created the guard. Exercise the first
		// registration when no committed guard exists yet.
		if _, err := store.DB.ExecContext(ctx, store.bind("DELETE FROM af_execution_job_admissions WHERE tenant_id=?"), tenant); err != nil {
			t.Fatal(err)
		}
		config := cfg
		reader := scheduleAdmissionReader{MetadataReader: f.meta, entered: make(chan bool, 1), resume: make(chan struct{})}
		config.Store, config.ExternalWorkers, config.Metadata = store, true, reader
		previous := app
		app = NewHandler(config)
		defer func() {
			app = previous
			_, _ = store.DB.Exec(store.bind("DELETE FROM af_execution_schedules WHERE tenant_id=?"), tenant)
		}()
		resume := sync.OnceFunc(func() { close(reader.resume) })
		defer resume()
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- call("POST", "/execution/schedules", "lifecycle", strings.TrimSuffix(validBody, "}")+`,"everySeconds":60}`, tenant)
		}()
		select {
		case locked := <-reader.entered:
			if !locked {
				t.Fatal("registration read Metadata without its lifecycle lock")
			}
		case w := <-done:
			t.Fatalf("registration returned before reading Metadata: HTTP %d", w.Code)
		case <-time.After(3 * time.Second):
			t.Fatal("registration did not read Metadata")
		}
		check := func(scope string, final, want bool) {
			t.Helper()
			found, err := store.hasActiveDefinitionSchedule(ctx, scope, f.fn.ID, final)
			if err != nil || found != want {
				t.Fatalf("schedule impact final=%t: got %v want %v err=%v", final, found, want, err)
			}
		}
		check(tenant, false, false)
		check(tenant+"-other", true, false)
		var conflict *apiError
		if _, err := store.hasActiveDefinitionSchedule(ctx, tenant, f.fn.ID, true); !errors.As(err, &conflict) || conflict.code != "execution_admission_busy" {
			t.Fatalf("in-flight registration did not block final lifecycle check: %v", err)
		}
		resume()
		w := <-done
		var rule c.ScheduleSummary
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &rule) != nil {
			t.Fatalf("registration failed: HTTP %d", w.Code)
		}
		check(tenant, true, true)
		check(tenant+"-other", true, false)
		if _, err := store.DB.Exec(store.bind("UPDATE af_execution_schedules SET expires_at=UNIX_TIMESTAMP() WHERE tenant_id=? AND id=?"), tenant, rule.ID); err != nil {
			t.Fatal(err)
		}
		check(tenant, true, false)
	})
	t.Run("ScheduleAtomicAdmission", func(t *testing.T) {
		config := cfg
		config.Store, config.ExternalWorkers = store, true
		previous := app
		app = NewHandler(config)
		defer func() {
			app = previous
			_, _ = store.DB.Exec(store.bind("DELETE FROM af_execution_schedules WHERE tenant_id=?"), tenant)
			_, _ = store.DB.Exec(store.bind("DELETE FROM af_execution_invocations WHERE tenant_id=? AND request_key LIKE 'schedule:%'"), tenant)
		}()
		scheduleBody := strings.TrimSuffix(validBody, "}") + `,"everySeconds":60}`
		created := call("POST", "/execution/schedules", "schedule-request", scheduleBody, tenant)
		var rule c.ScheduleSummary
		if created.Code != 201 || json.Unmarshal(created.Body.Bytes(), &rule) != nil {
			t.Fatalf("create schedule: %d %s", created.Code, created.Body)
		}
		replayed := call("POST", "/execution/schedules", "schedule-request", scheduleBody, tenant)
		var existing c.ScheduleSummary
		if replayed.Code != 200 || json.Unmarshal(replayed.Body.Bytes(), &existing) != nil || !reflect.DeepEqual(existing, rule) {
			t.Fatalf("replayed schedule: %d %s", replayed.Code, replayed.Body)
		}
		withPolicy := func(policy string) string {
			return strings.TrimSuffix(scheduleBody, "}") + `,"backlogPolicy":"` + policy + `"}`
		}
		if w := call("POST", "/execution/schedules", "schedule-request", withPolicy("coalesce"), tenant); w.Code != 200 {
			t.Fatalf("explicit default did not replay the legacy request: HTTP %d", w.Code)
		}
		if w := call("POST", "/execution/schedules", "schedule-request", withPolicy("catch_up"), tenant); w.Code != 409 {
			t.Fatalf("same key with a changed policy: HTTP %d", w.Code)
		}
		if w := call("POST", "/execution/schedules", "", withPolicy("unknown"), tenant); w.Code != 422 {
			t.Fatalf("unknown policy: HTTP %d", w.Code)
		}
		if changed := call("POST", "/execution/schedules", "schedule-request", strings.Replace(scheduleBody, ":60}", ":120}", 1), tenant); changed.Code != 409 {
			t.Fatalf("changed schedule request: %d %s", changed.Code, changed.Body)
		}
		past := time.Now().Unix() - 180
		if _, err := store.DB.Exec(store.bind("UPDATE af_execution_schedules SET next_at=? WHERE tenant_id=? AND id=?"), past, tenant, rule.ID); err != nil {
			t.Fatal(err)
		}
		worker := newExecutionHandler(config)
		last := func(outcome string) c.ScheduleTrigger {
			t.Helper()
			var page struct{ Data []c.ScheduleSummary }
			w := call("GET", "/execution/schedules", "", "", tenant)
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Data) != 1 || page.Data[0].LastTrigger == nil || page.Data[0].LastTrigger.Outcome != outcome {
				t.Fatalf("expected trigger outcome %s, got %s", outcome, w.Body)
			}
			return *page.Data[0].LastTrigger
		}
		unavailable.Store(true)
		worker.scheduleTick(ctx, store)
		unavailable.Store(false)
		retry := last("retrying")
		if retry.DueAt != past || retry.RetryAt <= time.Now().Unix() || retry.JobID != "" {
			t.Fatal("failed slot was not preserved for retry")
		}
		// A restarted replica must respect the retry time even though next_at
		// remains in the past. Advance only the test clock for the next claim.
		worker = newExecutionHandler(config)
		worker.scheduleTick(ctx, store)
		if last("retrying") != retry {
			t.Fatal("restart consumed an occurrence during backoff")
		}
		var other c.ScheduleSummary
		w := call("POST", "/execution/schedules", "during-backoff", scheduleBody, tenant)
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &other) != nil {
			t.Fatal("could not register another rule during backoff")
		}
		if _, err := store.DB.Exec(store.bind("UPDATE af_execution_schedules SET next_at=UNIX_TIMESTAMP()-1 WHERE tenant_id=? AND id=?"), tenant, other.ID); err != nil {
			t.Fatal(err)
		}
		worker.scheduleTick(ctx, store)
		var otherJob string
		if err := store.DB.QueryRow(store.bind("SELECT last_job_id FROM af_execution_schedules WHERE tenant_id=? AND id=? AND last_outcome='queued'"), tenant, other.ID).Scan(&otherJob); err != nil || otherJob == "" {
			t.Fatalf("one retry starved another rule: %v", err)
		}
		if call("DELETE", "/execution/schedules/"+other.ID, "", "", tenant).Code != 204 {
			t.Fatal("could not stop comparison rule")
		}
		if _, err := store.cancelJob(ctx, tenant, "user", otherJob); err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB.Exec(store.bind("UPDATE af_execution_schedules SET retry_at=UNIX_TIMESTAMP() WHERE tenant_id=? AND id=?"), tenant, rule.ID); err != nil {
			t.Fatal(err)
		}
		var group sync.WaitGroup
		for range 2 {
			group.Go(func() { worker.scheduleTick(ctx, store) })
		}
		group.Wait()
		var count int
		if err := store.DB.QueryRow(store.bind("SELECT COUNT(*) FROM af_execution_invocations WHERE tenant_id=? AND request_key LIKE ?"), tenant, "schedule:"+rule.ID+":%").Scan(&count); err != nil || count != 1 {
			t.Fatalf("expected one task after concurrent ticks: count=%d err=%v", count, err)
		}
		queued := last("queued")
		if queued.DueAt != past || queued.RetryAt != 0 || queued.JobID == "" {
			t.Fatal("recovered admission did not keep the original slot")
		}
		triggerAgain := func() {
			t.Helper()
			if _, err := store.DB.Exec(store.bind("UPDATE af_execution_schedules SET next_at=UNIX_TIMESTAMP()-1 WHERE tenant_id=? AND id=?"), tenant, rule.ID); err != nil {
				t.Fatal(err)
			}
			worker.scheduleTick(ctx, store)
		}
		triggerAgain()
		if last("overlap").JobID != "" {
			t.Fatal("overlap reported a new task")
		}
		if _, err := store.cancelJob(ctx, tenant, "user", queued.JobID); err != nil {
			t.Fatal(err)
		}
		defer store.DB.Exec(store.bind("DELETE FROM af_execution_invocations WHERE tenant_id=? AND request_key LIKE 'fill-schedule-%'"), tenant)
		var fillerID string
		for range 32 {
			now := time.Now().UTC()
			load := Record{TenantID: tenant, SubjectID: "user", RequestKey: "fill-schedule-" + c.NewID(), DeadlineAt: now,
				Job: &jobAdmission{ExpiresAt: now.Add(time.Minute)}, Invocation: c.Invocation{ID: c.NewID(), Status: "queued", CreatedAt: now.Format(jobTimeLayout)}}
			if ok, err := store.admitJob(ctx, load); !ok || err != nil {
				t.Fatalf("fill schedule tenant: %v", err)
			}
			fillerID = load.Invocation.ID
		}
		triggerAgain()
		if last("queue_full").JobID != "" {
			t.Fatal("full queue reported a new task")
		}
		list := call("GET", "/execution/schedules", "", "", tenant+"-other")
		if list.Code != 401 || strings.Contains(list.Body.String(), rule.ID) {
			t.Fatalf("cross-tenant list: %d %s", list.Code, list.Body)
		}
		if deleted := call("DELETE", "/execution/schedules/"+rule.ID, "", "", tenant); deleted.Code != 204 {
			t.Fatalf("delete schedule: %d %s", deleted.Code, deleted.Body)
		}
		if retry := call("POST", "/execution/schedules", "schedule-request", scheduleBody, tenant); retry.Code != 409 {
			t.Fatalf("stopped schedule was recreated: %d %s", retry.Code, retry.Body)
		}
		scheduleAt := func(policy string, due int64) c.ScheduleSummary {
			t.Helper()
			w := call("POST", "/execution/schedules", c.NewID(), withPolicy(policy), tenant)
			var result c.ScheduleSummary
			if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.BacklogPolicy != policy {
				t.Fatalf("create %s rule: HTTP %d", policy, w.Code)
			}
			if _, err := store.DB.Exec(store.bind("UPDATE af_execution_schedules SET next_at=? WHERE tenant_id=? AND id=?"), due, tenant, result.ID); err != nil {
				t.Fatal(err)
			}
			return result
		}
		past = time.Now().Unix() - 125
		skip := scheduleAt("skip_missed", past)
		worker.scheduleTick(ctx, store)
		if missed := last("missed"); missed.DueAt != past || missed.RetryAt != 0 || missed.JobID != "" {
			t.Fatal("skip policy retained a stale occurrence")
		}
		var future int64
		if err := store.DB.QueryRow(store.bind("SELECT next_at FROM af_execution_schedules WHERE tenant_id=? AND id=?"), tenant, skip.ID).Scan(&future); err != nil || future != past+180 {
			t.Fatalf("expected first future slot after skipping all missed slots: %v", err)
		}
		if call("DELETE", "/execution/schedules/"+skip.ID, "", "", tenant).Code != 204 {
			t.Fatal("could not stop skip rule")
		}
		catch := scheduleAt("catch_up", past)
		releaseBackoff := func() {
			t.Helper()
			if _, err := store.DB.Exec(store.bind("UPDATE af_execution_schedules SET retry_at=0 WHERE tenant_id=? AND id=?"), tenant, catch.ID); err != nil {
				t.Fatal(err)
			}
		}
		worker.scheduleTick(ctx, store)
		waiting := last("waiting_queue")
		if waiting.DueAt != past || waiting.RetryAt <= time.Now().Unix() {
			t.Fatal("full queue consumed the oldest slot")
		}
		if _, err := store.cancelJob(ctx, tenant, "user", fillerID); err != nil {
			t.Fatal(err)
		}
		// A second worker that selected the same slot before the first
		// recorded backoff cannot advance it with an earlier authority result.
		if err := store.advanceSchedule(ctx, Record{TenantID: tenant, SubjectID: "user"}, catch.ID, past, future, "rejected", true); err != nil {
			t.Fatal(err)
		}
		if last("waiting_queue") != waiting {
			t.Fatal("stale worker advanced a slot during backoff")
		}
		releaseBackoff()
		worker.scheduleTick(ctx, store)
		first := last("queued")
		if first.DueAt != past || first.JobID == "" {
			t.Fatal("did not resume the oldest slot")
		}
		for range 2 {
			group.Go(func() { worker.scheduleTick(ctx, store) })
		}
		group.Wait()
		if w := last("waiting_overlap"); w.DueAt != past+60 || w.RetryAt <= time.Now().Unix() || w.JobID != "" {
			t.Fatal("overlap did not preserve the adjacent slot")
		}
		if _, err := store.cancelJob(ctx, tenant, "user", first.JobID); err != nil {
			t.Fatal(err)
		}
		releaseBackoff()
		worker.scheduleTick(ctx, store)
		if second := last("queued"); second.DueAt != past+60 || second.JobID == "" || second.JobID == first.JobID {
			t.Fatal("second slot did not receive its own job")
		}
		worker.scheduleTick(ctx, store)
		last("waiting_overlap")
		if call("DELETE", "/execution/schedules/"+catch.ID, "", "", tenant).Code != 204 {
			t.Fatal("could not stop waiting catch-up rule")
		}
		releaseBackoff()
		worker.scheduleTick(ctx, store)
		if err := store.DB.QueryRow(store.bind("SELECT COUNT(*) FROM af_execution_invocations WHERE tenant_id=? AND request_key LIKE ?"), tenant, "schedule:"+catch.ID+":%").Scan(&count); err != nil || count != 2 {
			t.Fatalf("stopped catch-up rule created extra jobs: %d, %v", count, err)
		}
	})
	t.Run("DelegatedJobRevocation", func(t *testing.T) {
		config := cfg
		config.Store, config.ExternalWorkers = store, true
		previous := app
		app = NewHandler(config)
		defer func() {
			app = previous
			_, _ = store.DB.Exec(store.bind("DELETE FROM af_execution_schedules WHERE tenant_id=?"), tenant)
			_, _ = store.DB.Exec(store.bind("DELETE FROM af_execution_invocations WHERE tenant_id=? AND request_key LIKE 'schedule:%'"), tenant)
		}()
		worker := newExecutionHandler(config)
		for _, stop := range []bool{true, false} {
			body := strings.TrimSuffix(validBody, "}") + `,"everySeconds":86400,"delegationDays":60}`
			w := call("POST", "/execution/schedules", "", body, tenant)
			var rule c.ScheduleSummary
			if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &rule) != nil {
				t.Fatalf("create delegated schedule: %s", w.Body)
			}
			if _, err := store.DB.Exec(store.bind("UPDATE af_execution_schedules SET next_at=UNIX_TIMESTAMP()-1 WHERE tenant_id=? AND id=?"), tenant, rule.ID); err != nil {
				t.Fatal(err)
			}
			worker.scheduleTick(ctx, store)
			var id string
			if err := store.DB.QueryRow(store.bind("SELECT last_job_id FROM af_execution_schedules WHERE tenant_id=? AND id=? AND last_outcome='queued'"), tenant, rule.ID).Scan(&id); err != nil {
				t.Fatal(err)
			}
			record, err := store.FindID(ctx, tenant, "user", id)
			if err != nil {
				t.Fatal(err)
			}
			if record.Job.DelegatedScheduleID != rule.ID || worker.checkJobAccess(ctx, record) != nil {
				t.Fatal("task not bound to active delegation")
			}
			if stop {
				if call("DELETE", "/execution/schedules/"+rule.ID, "", "", tenant).Code != 204 {
					t.Fatal("cannot revoke delegation")
				}
			} else if _, err = store.DB.Exec(store.bind("UPDATE af_execution_schedules SET expires_at=UNIX_TIMESTAMP() WHERE tenant_id=? AND id=?"), tenant, rule.ID); err != nil {
				t.Fatal(err)
			}
			record.Invocation.Attempt = 1
			worker.computeJob(ctx, &record)
			if record.Invocation.Status != "failed" || len(record.Invocation.Output) != 0 {
				t.Fatal("revoked or expired delegation still ran queued work")
			}
			if _, err := store.cancelJob(ctx, tenant, "user", id); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("DamagedScheduleRecovery", func(t *testing.T) {
		config := cfg
		config.Store, config.ExternalWorkers = store, true
		previous := app
		app = NewHandler(config)
		defer func() {
			app = previous
			_, _ = store.DB.Exec(store.bind("DELETE FROM af_execution_schedules WHERE tenant_id=?"), tenant)
		}()
		body := strings.TrimSuffix(validBody, "}") + `,"everySeconds":60}`
		for _, damage := range []struct {
			raw         string
			knownTarget bool
		}{
			{raw: "{"},
			{raw: `{"id":"wrong","input":{"secret":"private-input"}}`},
			{raw: `{"id":"RULE","definitionId":"*","everySeconds":60}`},
			{raw: `{"id":"RULE","definitionId":"fn","everySeconds":0,"sessionFingerprint":"` + strings.Repeat("a", 64) + `"}`, knownTarget: true},
			{raw: `{"id":"RULE","definitionId":"fn","everySeconds":60,"backlogPolicy":"unknown","sessionFingerprint":"` + strings.Repeat("a", 64) + `"}`, knownTarget: true},
			{raw: strings.Repeat("x", maxStoredScheduleBytes+1)},
		} {
			key := c.NewID()
			w := call("POST", "/execution/schedules", key, body, tenant)
			var rule c.ScheduleSummary
			if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &rule) != nil {
				t.Fatalf("create schedule: HTTP %d", w.Code)
			}
			if _, err := store.DB.Exec(store.bind("UPDATE af_execution_schedules SET schedule_json=?,next_at=0 WHERE tenant_id=? AND id=?"), strings.ReplaceAll(damage.raw, "RULE", rule.ID), tenant, rule.ID); err != nil {
				t.Fatal(err)
			}
			found, err := store.hasActiveDefinitionSchedule(ctx, tenant, "fn", true)
			var failure *apiError
			if damage.knownTarget {
				if !found || err != nil {
					t.Fatalf("known target of damaged rule was lost: found=%t err=%v", found, err)
				}
			} else if found || !errors.As(err, &failure) || failure.code != "execution_impact_unavailable" {
				t.Fatalf("unknown target was treated as resolved: found=%t err=%v", found, err)
			}
			list := call("GET", "/execution/schedules", "", "", tenant)
			var page struct{ Data []c.ScheduleSummary }
			if list.Code != 200 || json.Unmarshal(list.Body.Bytes(), &page) != nil || len(page.Data) != 1 ||
				page.Data[0].ID != rule.ID || !page.Data[0].Invalid || page.Data[0].DefinitionID != "" || strings.Contains(list.Body.String(), "private-input") {
				t.Fatal("damaged schedule could not be located safely by its owner")
			}
			assertConflict := func() {
				t.Helper()
				response := call("POST", "/execution/schedules", key, body, tenant)
				var failure c.Error
				if response.Code != 409 || json.Unmarshal(response.Body.Bytes(), &failure) != nil || failure.Code != "schedule_record_invalid" {
					t.Fatalf("duplicate registration of damaged schedule: HTTP %d %s", response.Code, failure.Code)
				}
			}
			assertConflict()
			newExecutionHandler(config).scheduleTick(ctx, store)
			assertConflict()
			var stopped bool
			if err := store.DB.QueryRow(store.bind("SELECT stopped FROM af_execution_schedules WHERE tenant_id=? AND id=?"), tenant, rule.ID).Scan(&stopped); err != nil || !stopped {
				t.Fatalf("worker did not retain the stopped rule: %v", err)
			}
			var jobs int
			if err := store.DB.QueryRow(store.bind("SELECT COUNT(*) FROM af_execution_invocations WHERE tenant_id=? AND request_key LIKE ?"), tenant, "schedule:"+rule.ID+":%").Scan(&jobs); err != nil || jobs != 0 {
				t.Fatal("damaged schedule generated a job")
			}
		}
	})
	body := strings.Replace(validBody, `{"definitionId"`, `{"async":true,"definitionId"`, 1)
	t.Run("LateDefinitionAdmission", func(t *testing.T) {
		defer f.meta.set(f.fn)
		submitted := invocation(t, call("POST", collection, "late-definition-job", body, tenant), 202)
		running, err := store.leaseJob(ctx)
		if err != nil || running.Invocation.ID != submitted.ID {
			t.Fatalf("lease late-admitted job: %v", err)
		}
		worker := handler{cfg: cfg, jobs: store}
		worker.runJob(ctx, running)
		saved, err := store.FindID(ctx, tenant, "user", submitted.ID)
		if err != nil || saved.Invocation.Status != "failed" || saved.Invocation.Error == nil ||
			saved.Invocation.Error.Code != "authorization_or_definition_changed" || f.runner.calls.Load() != 0 {
			t.Fatalf("late job did not fail before starting the runner: status=%s err=%v", saved.Invocation.Status, err)
		}
		if pending, err := store.hasUnfinishedDefinitionInvocation(ctx, tenant, f.fn.ID); err != nil || pending {
			t.Fatalf("terminal job still counted as unfinished: pending=%v err=%v", pending, err)
		}
	})
	job := invocation(t, call("POST", collection, "same-job", body, tenant), 202)
	path := collection + "/" + job.ID
	if job.Status != "queued" || job.FirstClaimedAt != "" || invocation(t, call("POST", collection, "same-job", body, tenant), 202).ID != job.ID {
		t.Fatal("idempotent task admission did not return the same queued task")
	}
	if w := call("POST", collection, "same-job", validBody, tenant); w.Code != 409 {
		t.Fatalf("same key switched execution mode: %d", w.Code)
	}
	var winners []Record
	var mutex sync.Mutex
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() {
			lease, err := store.leaseJob(ctx)
			if errors.Is(err, sql.ErrNoRows) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			mutex.Lock()
			winners = append(winners, lease)
			mutex.Unlock()
		})
	}
	workers.Wait()
	if len(winners) != 1 || winners[0].Invocation.ID != job.ID || winners[0].Invocation.Attempt != 1 {
		t.Fatalf("unexpected lease winners: %d", len(winners))
	}
	firstClaimedAt := winners[0].Invocation.FirstClaimedAt
	if _, err := time.Parse(time.RFC3339Nano, firstClaimedAt); err != nil {
		t.Fatalf("invalid first claim timestamp: %v", err)
	}
	if _, err := store.cancelJob(ctx, tenant+"-other", "user", job.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("cross-tenant cancel: %v", err)
	}
	if _, err := store.DB.Exec(store.bind("UPDATE af_execution_invocations SET deadline_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE tenant_id=? AND id=?"), tenant, job.ID); err != nil {
		t.Fatal(err)
	}
	old := winners[0]
	closeJob(&old, "succeeded", "", "")
	if saved, err := store.finishJob(ctx, old); err != nil || saved {
		t.Fatalf("expired lease completion saved=%v: %v", saved, err)
	}
	if state := invocation(t, call("GET", path, "", "", tenant), 202); state.Status != "running" {
		t.Fatalf("expired attempt published a result: %s", state.Status)
	}
	cfg.WorkerContext, stop = context.WithCancel(ctx)
	defer stop()
	cfg.ExternalWorkers = true
	app = NewHandler(cfg)
	workerDone := make(chan error, 1)
	go func(config Config) { workerDone <- RunWorker(config.WorkerContext, config) }(cfg)
	defer func(cancel context.CancelFunc) {
		cancel()
		if err := <-workerDone; err != nil {
			t.Errorf("standalone worker: %v", err)
		}
	}(stop)
	for deadline := time.Now().Add(8 * time.Second); ; {
		response := call("GET", path, "", "", tenant)
		if response.Code == 200 {
			state := invocation(t, response, 200)
			if state.Status != "succeeded" || state.Attempt != 2 || state.FirstClaimedAt != firstClaimedAt || string(state.Output["fn-out"]) != `"9007199254740993.10"` {
				t.Fatalf("unexpected recovered task: %+v", state)
			}
			break
		}
		if response.Code != 202 || time.Now().After(deadline) {
			t.Fatalf("recovered task did not complete: %d %s", response.Code, response.Body)
		}
		time.Sleep(25 * time.Millisecond)
	}
	stop()
	cfg.WorkerContext = stopped
	app = NewHandler(cfg)
	job = invocation(t, call("POST", collection, "cancel-job", body, tenant), 202)
	running, err := store.leaseJob(ctx)
	if err != nil || running.Invocation.ID != job.ID {
		t.Fatalf("claim cancel fixture: %v", err)
	}
	path = collection + "/" + job.ID
	for range 2 {
		if state := invocation(t, call("DELETE", path, "", "", tenant), 200); state.Status != "canceled" {
			t.Fatalf("cancelled task status: %s", state.Status)
		}
	}
	closeJob(&running, "succeeded", "", "")
	if saved, err := store.finishJob(ctx, running); err != nil || saved {
		t.Fatalf("canceled lease completion saved=%v: %v", saved, err)
	}
	if state := invocation(t, call("GET", path, "", "", tenant), 200); state.Status != "canceled" || f.runner.calls.Load() != 1 {
		t.Fatal("cancelled task was overwritten")
	}
	job = invocation(t, call("POST", collection, "revoked-job", body, tenant), 202)
	running, err = store.leaseJob(ctx)
	if err != nil || running.Invocation.ID != job.ID {
		t.Fatalf("claim revoked fixture: %v", err)
	}
	f.auth.loggedOut.Store(true)
	worker := handler{cfg: cfg, jobs: store}
	worker.runJob(ctx, running)
	f.auth.loggedOut.Store(false)
	path = collection + "/" + job.ID
	state := invocation(t, call("GET", path, "", "", tenant), 200)
	if state.Status != "failed" || state.Error.Code != "authorization_or_definition_changed" || f.runner.calls.Load() != 1 {
		t.Fatalf("revoked session ran a job: %+v", state)
	}
	job = invocation(t, call("POST", collection, "stop-running-job", body, tenant), 202)
	running, err = store.leaseJob(ctx)
	if err != nil || running.Invocation.ID != job.ID {
		t.Fatalf("claim active cancellation fixture: %v", err)
	}
	started, done := make(chan struct{}), make(chan struct{})
	worker.cfg.Runner = &fakeRunner{run: func(ctx context.Context, _ *c.ScriptRuntime, _ map[string]json.RawMessage, _ string) (map[string]json.RawMessage, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	go func() {
		defer close(done)
		worker.runJob(ctx, running)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("Worker did not start the cancellation fixture")
	}
	path = collection + "/" + job.ID
	invocation(t, call("DELETE", path, "", "", tenant), 200)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not interrupt the Worker")
	}
	if state := invocation(t, call("GET", path, "", "", tenant), 200); state.Status != "canceled" {
		t.Fatalf("unexpected status after active cancellation: %s", state.Status)
	}
	priorityJob := invocation(t, call("POST", collection, "next-worker-slot", body, tenant), 202)
	observed := observedJobStore{jobStore: store, ready: make(chan struct{}, 1)}
	scheduler := handler{cfg: cfg, slots: make(chan struct{}, 1), jobs: observed}
	scheduler.slots <- struct{}{} // A synchronous request occupies the only slot.
	schedulerCtx, stopScheduler := context.WithCancel(ctx)
	defer stopScheduler()
	schedulerDone := make(chan struct{})
	go func() {
		defer close(schedulerDone)
		scheduler.workJobs(schedulerCtx)
	}()
	select {
	case <-observed.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not wait for a synchronous slot")
	}
	time.Sleep(50 * time.Millisecond)
	<-scheduler.slots
	select {
	case scheduler.slots <- struct{}{}:
		<-scheduler.slots
		t.Fatal("a synchronous arrival took the reserved worker slot")
	default:
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		saved, err := store.FindID(ctx, tenant, "user", priorityJob.ID)
		if err == nil && saved.Invocation.Status == "succeeded" {
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("waiting worker did not complete: %s, %v", saved.Invocation.Status, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	stopScheduler()
	<-schedulerDone
	for range 32 {
		invocation(t, call("POST", collection, c.NewID(), body, tenant), 202)
	}
	if w := call("POST", collection, c.NewID(), body, tenant); w.Code != 429 {
		t.Fatalf("queue limit: %d %s", w.Code, w.Body)
	}
	if state := invocation(t, call("POST", collection, "cancel-job", body, tenant), 200); state.Status != "canceled" {
		t.Fatal("queue limit blocked a valid idempotent replay")
	}
	var page c.InvocationPage
	response := call("GET", collection, "", "", tenant)
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &page) != nil || len(page.Data) != 20 || page.NextCursor == "" {
		t.Fatalf("invalid first job page: %d %s", response.Code, response.Body)
	}
	var next c.InvocationPage
	response = call("GET", collection+"?cursor="+page.NextCursor, "", "", tenant)
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &next) != nil || len(next.Data) == 0 || next.Data[0].ID == page.Data[19].ID {
		t.Fatalf("invalid continuation: %d %s", response.Code, response.Body)
	}
	if foreign, err := store.listJobs(ctx, tenant, "another-user", "9999", "", 20); err != nil || len(foreign) != 0 {
		t.Fatalf("foreign job history exposed: %v", err)
	}
	if _, err := store.DB.Exec(store.bind("UPDATE af_execution_invocations SET job_purge_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE tenant_id=? AND status='canceled'"), tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FindKey(ctx, tenant, "user", "cancel-job"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired key visible before sweep: %v", err)
	}
	if _, err := store.FindID(ctx, tenant, "user", job.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired task visible before sweep: %v", err)
	}
	if _, err := store.cancelJob(ctx, tenant, "user", job.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired task cancel found an old task: %v", err)
	}
	if err := store.purgeJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FindKey(ctx, tenant, "user", "cancel-job"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired task and idempotency key survived retention: %v", err)
	}
	leased, err := store.leaseJob(ctx)
	if err != nil {
		t.Fatal(err)
	}
	unavailable.Store(true)
	worker.runJob(ctx, leased)
	unavailable.Store(false)
	retried, err := store.FindID(ctx, tenant, "user", leased.Invocation.ID)
	if err != nil || retried.Invocation.Status != "queued" || retried.Invocation.Error == nil || retried.Invocation.Error.Code != "job_authority_unavailable" {
		t.Fatalf("transient authority failure was not rescheduled: %+v %v", retried.Invocation, err)
	}
	var scheduled bool
	if err := store.DB.QueryRow(store.bind("SELECT deadline_at>UTC_TIMESTAMP(6) FROM af_execution_invocations WHERE tenant_id=? AND id=?"), tenant, leased.Invocation.ID).Scan(&scheduled); err != nil || !scheduled {
		t.Fatalf("retry was not delayed: %v", err)
	}
	// The quota test leaves 31 other ready jobs. Put this retry before
	// those jobs regardless of how long the assertions above took.
	if _, err := store.DB.Exec(store.bind("UPDATE af_execution_invocations SET deadline_at=UTC_TIMESTAMP(6)-INTERVAL 1 DAY WHERE tenant_id=? AND id=?"), tenant, leased.Invocation.ID); err != nil {
		t.Fatal(err)
	}
	recovered, err := store.leaseJob(ctx)
	if err != nil || recovered.Invocation.ID != leased.Invocation.ID || recovered.Invocation.Attempt != 2 {
		t.Fatalf("retry could not be claimed after its delay: %v", err)
	}
	worker.cfg.Runner = f.runner
	worker.runJob(ctx, recovered)
	state = invocation(t, call("GET", collection+"/"+leased.Invocation.ID, "", "", tenant), 200)
	if state.Status != "succeeded" || state.Error != nil {
		t.Fatalf("recovered attempt retained an error: %+v", state)
	}
}
