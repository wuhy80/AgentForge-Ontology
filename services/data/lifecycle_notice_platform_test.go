package data

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func TestMySQLLifecycleNoticeDelivery(t *testing.T) {
	testLifecycleNoticeDelivery(t, "mysql")
}

func TestPostgreSQLLifecycleNoticeDelivery(t *testing.T) {
	testLifecycleNoticeDelivery(t, "postgresql")
}

func testLifecycleNoticeDelivery(t *testing.T, driver string) {
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_MANAGED_TEST_DSN")

	t.Run("RecipientsAndVisibility", func(t *testing.T) {
		shared, configured, assignee := c.NewID(), c.NewID(), c.NewID()
		hidden, denied := c.NewID(), c.NewID()
		var hideShared atomic.Bool
		f := newLifecycleNoticeFixture(t, engine, []string{shared, configured}, func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			dec := allowed()
			if req.Operation == "instance.read" {
				switch {
				case p.Subject == denied:
					return c.Decision{}, nil
				case p.Subject == hidden || p.Subject == shared && hideShared.Load():
					dec.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D2")}
				}
			}
			return dec, nil
		})
		f.follow(f.p.Subject, shared, hidden, denied, "Reader", "reader")
		// Ordinary pending approvals contribute recipients without a stage binding.
		for state, subject := range map[string]string{"pending": assignee, "approved": c.NewID()} {
			f.exec(`INSERT INTO af_data_record_approvals
				(tenant_id,schema_id,entity_id,id,assignee,submitted_by,submitted_at,state,note)
				VALUES (?,?,?,?,?,?,`+f.h.platformNow()+`,?,'')`,
				f.d.TenantID, f.d.ID, f.record, c.NewID(), subject, f.p.Subject, state)
		}
		run := f.transition("")
		f.notices(run, shared, configured, assignee, "Reader", "reader")

		inbox := func() c.RecordNoticePage {
			t.Helper()
			ctx := platform.WithPrincipal(t.Context(), c.Principal{TenantID: f.p.TenantID, Subject: shared})
			w := httptest.NewRecorder()
			f.app.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/data/inbox/notifications", nil))
			if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("invalid lifecycle inbox response, HTTP %d", w.Code)
			}
			return mutationDecode[c.RecordNoticePage](t, w)
		}
		page := inbox()
		if len(page.Data) != 1 || page.Data[0].Kind != lifecycleNoticeKind || page.Data[0].ID != run ||
			page.Data[0].RecordID != f.record || page.Unread == nil || page.Unread.Count != 1 {
			t.Fatal("expected one unread transition for the shared recipient")
		}
		hideShared.Store(true)
		if page = inbox(); len(page.Data) != 0 || page.Unread == nil || page.Unread.Count != 0 {
			t.Fatal("lost row access did not hide the transition and unread count")
		}
	})

	t.Run("SavepointAndManualRetry", func(t *testing.T) {
		account, former, current := c.NewID(), c.NewID(), c.NewID()
		var reads atomic.Int32
		var denyPatch atomic.Bool
		f := newLifecycleNoticeFixture(t, engine, []string{account}, func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			if req.Operation == "instance.patch" && denyPatch.Load() {
				return c.Decision{}, nil
			}
			dec := allowed()
			if p.Subject == account && req.Operation == "instance.read" {
				switch reads.Add(1) {
				case 2:
					// All inserts have completed when the final read decision changes.
					dec.State = "changed"
				case 3:
					return c.Decision{}, context.DeadlineExceeded
				}
			}
			return dec, nil
		})
		f.follow(former)
		run := f.transition("authorization_changed")
		f.notices(run)
		retry := "/" + f.record + "/lifecycle/runs/" + run + "/retry-notification"
		other := *f.managedMutationTest
		other.p.Subject = c.NewID()
		other.call("POST", retry, nil, "", 404)
		denyPatch.Store(true)
		f.call("POST", retry, nil, "", 403)
		denyPatch.Store(false)
		f.call("POST", retry, nil, "", 503)
		f.checkRun(run, "authorization_unavailable")
		f.notices(run)

		// Retry against the current followers, then repeat after success.
		f.exec("DELETE FROM af_data_record_follows WHERE "+lifecycleStageScope+" AND subject_id=?", f.p.TenantID, f.d.ID, f.record, former)
		f.follow(current)
		var codes [2]int
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range codes {
			wg.Go(func() {
				<-start
				codes[i] = f.request("POST", retry, nil, "").Code
			})
		}
		close(start)
		wg.Wait()
		if codes != [2]int{204, 204} || f.call("POST", retry, nil, "", 204).Header().Get("Cache-Control") != "no-store" || reads.Load() != 5 {
			t.Fatalf("manual retries did not share one successful delivery, statuses %v, reads %d", codes, reads.Load())
		}
		f.checkRun(run, "")
		f.notices(run, account, current)
	})

	t.Run("BudgetAndStatementRollback", func(t *testing.T) {
		f := newLifecycleNoticeFixture(t, engine, nil, nil)
		subjects := make([]string, 201)
		for i := range subjects {
			subjects[i] = c.NewID()
		}
		f.follow(subjects...)
		run := f.transition("lifecycle_notice_budget")
		f.notices(run)
		// A real duplicate on the second insert invalidates the PostgreSQL
		// transaction until ROLLBACK TO SAVEPOINT. Only the seed may survive.
		f.exec("DELETE FROM af_data_record_follows WHERE "+lifecycleStageScope, f.p.TenantID, f.d.ID, f.record)
		f.follow("first", "second")
		f.exec(`INSERT INTO af_data_record_notices (tenant_id,subject_id,id,schema_id,entity_id,created_at,kind)
			VALUES (?,?,?,?,?,`+f.h.platformNow()+`,?)`, f.p.TenantID, "second", run, f.d.ID, f.record, lifecycleNoticeKind)
		if err := f.h.retryLifecycleDelivery(t.Context(), f.p, f.d.ID, f.record, run); err == nil {
			t.Fatal("duplicate notice did not fail delivery")
		}
		f.checkRun(run, "delivery_failed")
		f.notices(run, "second")
		f.exec("DELETE FROM af_data_record_notices WHERE "+lifecycleStageScope+" AND id=? AND subject_id=?", f.p.TenantID, f.d.ID, f.record, run, "second")
		f.call("POST", "/"+f.record+"/lifecycle/runs/"+run+"/retry-notification", nil, "", 204)
		f.checkRun(run, "")
		f.notices(run, "first", "second")
	})

	t.Run("Batch", func(t *testing.T) {
		// retryLifecycleBatch scans all tenants, even with a tenant-specific fixture.
		if os.Getenv("DATA_TEST_LIFECYCLE_NOTICE") != "1" {
			t.Skip("requires DATA_TEST_LIFECYCLE_NOTICE=1 and a dedicated disposable database")
		}
		var occupied bool
		const existing = "SELECT EXISTS(SELECT 1 FROM af_data_record_lifecycle_runs WHERE notification_failed=TRUE)"
		if err := engine.DB().QueryRowContext(t.Context(), existing).Scan(&occupied); err != nil || occupied {
			t.Fatal("refusing to scan a database with unverified or unrelated failed lifecycle notices")
		}
		testLifecycleNoticeBatch(t, engine)
	})
}

type lifecycleNoticeFixture struct {
	*managedMutationTest
	h      *handler
	record string
}

func newLifecycleNoticeFixture(t *testing.T, engine *storage.Engine, accounts []string, authorize authorizerFunc) *lifecycleNoticeFixture {
	t.Helper()
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	d.Schema.Lifecycle = lifecycleDeclaration()
	d.Schema.Lifecycle.Stages[1].NotifyAccountIDs = accounts
	createManagedReadTable(t, engine, d)
	rows := &managedReadFixture{engine: engine, d: d}
	record, token := c.NewID(), c.NewID()
	rows.insert(t, d.TenantID, record, map[string]any{testFieldCode: record, testFieldDept: "D1"})

	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/metadata/definitions/"+d.ID ||
			r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-Tenant-ID") != d.TenantID {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"})
	}))
	t.Cleanup(meta.Close)
	cfg := Config{Engine: engine, MetadataURL: meta.URL, HTTPClient: meta.Client(), ServiceToken: token, CursorSecret: c.NewID(),
		Authorizer: authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			if p.TenantID != d.TenantID || req.ResourceID != d.ID || (req.Operation != "instance.read" && req.Operation != "instance.patch") {
				return c.Decision{}, nil
			}
			if authorize != nil {
				return authorize(ctx, p, req)
			}
			return allowed(), nil
		})}
	client := &managedMutationTest{t: t, db: engine.DB(), postgres: engine.Capabilities().Driver == "postgresql",
		d: d, p: c.Principal{TenantID: d.TenantID, Subject: c.NewID()}, app: NewHandler(cfg)}
	f := &lifecycleNoticeFixture{managedMutationTest: client, h: newDataHandler(cfg), record: record}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_record_notices", "af_data_record_follows", "af_data_record_approvals",
			"af_data_record_lifecycle_runs", "af_data_record_lifecycles", "af_data_outbox"} {
			stmt := f.h.platformBind("DELETE FROM " + table + " WHERE " + lifecycleStageScope)
			if _, err := client.db.ExecContext(ctx, stmt, d.TenantID, d.ID, record); err != nil {
				t.Errorf("clean up lifecycle notices in %s: %T", table, err)
			}
		}
	})
	return f
}

func (f *lifecycleNoticeFixture) exec(stmt string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), f.h.platformBind(stmt), args...); err != nil {
		f.t.Fatalf("prepare lifecycle notices: %T, state %s", err, postgresErrorCode(err))
	}
}

func (f *lifecycleNoticeFixture) follow(subjects ...string) {
	f.t.Helper()
	var args []any
	for _, subject := range subjects {
		args = append(args, f.p.TenantID, f.d.ID, f.record, subject)
	}
	f.exec("INSERT INTO af_data_record_follows (tenant_id,schema_id,entity_id,subject_id) VALUES "+
		strings.Repeat("(?,?,?,?),", len(subjects)-1)+"(?,?,?,?)", args...)
}

func (f *lifecycleNoticeFixture) transition(code string) string {
	f.t.Helper()
	f.call("POST", "/"+f.record+"/lifecycle/transitions", lifecycleTransitionBody(lifecycleSubmitMove, ""), "", 204)
	return f.checkRun("", code)
}

func (f *lifecycleNoticeFixture) checkRun(id, code string) string {
	t := f.t
	t.Helper()
	view := mutationDecode[c.RecordLifecycle](t, f.call("GET", "/"+f.record+"/lifecycle", nil, "", 200))
	if !view.Persisted || view.StageID != lifecycleReviewStage || len(view.History) != 1 {
		t.Fatal("notification attempt lost or repeated the committed transition")
	}
	for _, stage := range view.Stages {
		if len(stage.NotifyAccountIDs) > 0 {
			t.Fatal("record history disclosed configured recipients")
		}
	}
	run := view.History[0]
	if !uuidPattern.MatchString(run.ID) || id != "" && run.ID != id || run.TransitionID != lifecycleSubmitMove ||
		run.NotificationFailed != (code != "") || run.NotificationRetryAllowed != (code != "") || run.NotificationFailureCode != code {
		t.Fatalf("unexpected transition or retry state, failure %q, want %q", run.NotificationFailureCode, code)
	}
	if f.count("SELECT COUNT(*) FROM af_data_outbox WHERE "+lifecycleStageScope+" AND id=? AND event_type=?",
		f.p.TenantID, f.d.ID, f.record, run.ID, c.LifecycleTransitioned) != 1 {
		t.Fatal("missing committed lifecycle event")
	}
	return run.ID
}

func (f *lifecycleNoticeFixture) notices(run string, want ...string) {
	t := f.t
	t.Helper()
	const lookup = "SELECT subject_id,kind,is_read,created_at FROM af_data_record_notices WHERE " + lifecycleStageScope + " AND id=? ORDER BY subject_id"
	rows, err := f.db.QueryContext(t.Context(), f.h.platformBind(lookup), f.p.TenantID, f.d.ID, f.record, run)
	if err != nil {
		t.Fatalf("query lifecycle notices: %T", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var subject, kind string
		var read bool
		var at time.Time
		if err := rows.Scan(&subject, &kind, &read, &at); err != nil || kind != lifecycleNoticeKind || read || at.IsZero() {
			t.Fatal("invalid lifecycle notice")
		}
		got = append(got, subject)
	}
	slices.Sort(want)
	if rows.Err() != nil || !slices.Equal(got, want) {
		t.Fatalf("unexpected lifecycle recipients, got %d, want %d", len(got), len(want))
	}
}

func (f *lifecycleNoticeFixture) now() time.Time {
	f.t.Helper()
	var now time.Time
	if err := f.db.QueryRowContext(f.t.Context(), "SELECT "+f.h.platformNow()).Scan(&now); err != nil {
		f.t.Fatalf("read database clock: %T", err)
	}
	return now.UTC()
}

func testLifecycleNoticeBatch(t *testing.T, engine *storage.Engine) {
	t.Run("WindowAndLimit", func(t *testing.T) {
		account := c.NewID()
		f := newLifecycleNoticeFixture(t, engine, []string{account}, nil)
		now := f.now()
		seed := func(age, delay time.Duration) string {
			t.Helper()
			id := c.NewID()
			f.exec(`INSERT INTO af_data_record_lifecycle_runs
				(tenant_id,schema_id,entity_id,id,transition_id,from_stage_id,to_stage_id,actor,note,created_at,
				 notification_failed,notification_failure_code,notification_retry_at)
				VALUES (?,?,?,?,?,?,?,?,'',?,TRUE,'delivery_failed',?)`,
				f.p.TenantID, f.d.ID, f.record, id, lifecycleSubmitMove, lifecycleDraftStage, lifecycleReviewStage,
				f.p.Subject, now.Add(-age), now.Add(delay))
			return id
		}
		expired := seed(24*time.Hour+time.Minute, -time.Hour)
		future := seed(time.Hour, time.Hour)
		var due [17]string
		for i := range due {
			due[i] = seed(24*time.Hour-time.Minute, -time.Duration(len(due)-i)*time.Second)
		}
		batch := func() {
			t.Helper()
			if err := f.h.retryLifecycleBatch(t.Context()); err != nil {
				t.Fatalf("retry lifecycle batch: %T", err)
			}
		}
		batch()
		for _, id := range due[:16] {
			f.notices(id, account)
		}
		f.notices(due[16])
		batch()
		f.notices(due[16], account)
		f.notices(expired)
		f.notices(future)
		if f.count("SELECT COUNT(*) FROM af_data_record_lifecycle_runs WHERE "+lifecycleStageScope+
			" AND notification_failed=FALSE AND notification_failure_code=''", f.p.TenantID, f.d.ID, f.record) != len(due) {
			t.Fatal("batch did not clear exactly the eligible failures")
		}
		// The automatic window never removes the actor's manual retry.
		f.call("POST", "/"+f.record+"/lifecycle/runs/"+expired+"/retry-notification", nil, "", 204)
		f.notices(expired, account)
	})

	t.Run("ConcurrentClaims", func(t *testing.T) {
		account := c.NewID()
		var reads atomic.Int32
		var unavailable atomic.Bool
		unavailable.Store(true)
		f := newLifecycleNoticeFixture(t, engine, []string{account}, func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			if p.Subject == account && req.Operation == "instance.read" {
				reads.Add(1)
				if unavailable.Load() {
					return c.Decision{}, context.DeadlineExceeded
				}
			}
			return allowed(), nil
		})
		run := f.transition("authorization_unavailable")
		race := func() {
			t.Helper()
			var wg sync.WaitGroup
			start := make(chan struct{})
			var results [2]error
			for i := range results {
				wg.Go(func() {
					<-start
					results[i] = f.h.retryLifecycleBatch(t.Context())
				})
			}
			close(start)
			wg.Wait()
			if results[0] != nil || results[1] != nil {
				t.Fatalf("competing lifecycle scans failed: %T, %T", results[0], results[1])
			}
		}
		before := f.now()
		race()
		after := f.now()
		var retryAt time.Time
		const lookup = "SELECT notification_retry_at FROM af_data_record_lifecycle_runs WHERE " + lifecycleStageScope + " AND id=?"
		if err := f.db.QueryRowContext(t.Context(), f.h.platformBind(lookup), f.p.TenantID, f.d.ID, f.record, run).Scan(&retryAt); err != nil ||
			retryAt.Before(before.Add(5*time.Minute)) || retryAt.After(after.Add(5*time.Minute)) || reads.Load() != 2 {
			t.Fatal("expected exactly one failed worker attempt and a five-minute claim")
		}
		unavailable.Store(false)
		if err := f.h.retryLifecycleBatch(t.Context()); err != nil || reads.Load() != 2 {
			t.Fatal("a second scan ignored the unexpired claim")
		}
		f.checkRun(run, "authorization_unavailable")
		f.notices(run)
		f.exec("UPDATE af_data_record_lifecycle_runs SET notification_retry_at=? WHERE "+lifecycleStageScope+" AND id=?",
			before.Add(-time.Minute), f.p.TenantID, f.d.ID, f.record, run)
		race()
		if reads.Load() != 4 {
			t.Fatal("expected one authorization and one recheck after claim expiry")
		}
		f.checkRun(run, "")
		f.notices(run, account)
	})
}
