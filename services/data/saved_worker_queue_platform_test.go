package data

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedSnapshotQueue(t *testing.T) {
	testManagedSnapshotQueue(t, "mysql")
}

func TestPostgreSQLManagedSnapshotQueue(t *testing.T) {
	testManagedSnapshotQueue(t, "postgresql")
}

type savedQueueFixture struct {
	h                                    *handler
	tenant, other, owner, template, etag string
	now                                  time.Time
}

func (q *savedQueueFixture) exec(t *testing.T, statement string, args ...any) {
	t.Helper()
	res, err := q.h.cfg.Engine.DB().ExecContext(t.Context(), q.h.platformBind(statement), args...)
	if err != nil {
		t.Fatalf("write snapshot queue fixture: %T", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatal("expected exactly one snapshot fixture row")
	}
}

// Use the same template and subscriber identities across tenants. Only the
// fingerprint distinguishes their session checks, which stop before query execution.
func (q *savedQueueFixture) enqueue(t *testing.T, tenant, user string, due, expiry time.Time) string {
	t.Helper()
	fingerprint := digest(c.NewID())
	q.exec(t, `INSERT INTO af_data_saved_query_snapshots
		(tenant_id,user_id,template_owner,template_id,template_etag,config_id,fingerprint,params,interval_minutes,payload,checked_at,due_at,expires_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, tenant, user, q.owner, q.template, q.etag, c.NewID(), fingerprint,
		[]byte("{}"), 1, []byte(`{"data":[],"fields":[]}`), q.now.Add(-6*time.Hour), due, expiry)
	return fingerprint
}

type savedQueueState struct {
	failed       bool
	lease        sql.NullString
	checked, due time.Time
	payload      int
}

func (q *savedQueueFixture) state(t *testing.T, tenant, user string) savedQueueState {
	t.Helper()
	var s savedQueueState
	const query = "SELECT failed,lease_id,checked_at,due_at,OCTET_LENGTH(payload) FROM af_data_saved_query_snapshots WHERE " + snapshotKey
	err := q.h.cfg.Engine.DB().QueryRowContext(t.Context(), q.h.platformBind(query), tenant, user, q.template).
		Scan(&s.failed, &s.lease, &s.checked, &s.due, &s.payload)
	if err != nil {
		t.Fatalf("read snapshot queue state: %T", err)
	}
	s.checked, s.due = s.checked.UTC(), s.due.UTC()
	return s
}

func (q *savedQueueFixture) checkRetry(t *testing.T, user string) {
	t.Helper()
	s := q.state(t, q.tenant, user)
	if !s.failed || s.lease.Valid || s.payload != 0 || s.due.Before(q.now.Add(5*time.Minute)) || s.due.Sub(s.checked) < 5*time.Minute {
		t.Fatal("expected a failed refresh with cleared payload, released lease and at least five minutes before retry")
	}
}

func (q *savedQueueFixture) run(t *testing.T, checker savedQueryTestSession) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h := &handler{cfg: Config{Engine: q.h.cfg.Engine, SessionChecker: checker}}
	if err := h.refreshSnapshotBatch(ctx, q.tenant); err != nil {
		t.Fatalf("refresh snapshot queue: %T", err)
	}
}

func testManagedSnapshotQueue(t *testing.T, driver string) {
	engine := savedPlatformTestEngine(t, driver)
	db := engine.DB()
	h := &handler{cfg: Config{Engine: engine}}
	newQueue := func(t *testing.T) *savedQueueFixture {
		t.Helper()
		q := &savedQueueFixture{h: h, tenant: c.NewID(), other: c.NewID(), owner: c.NewID(), template: c.NewID(), etag: digest(c.NewID())}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for _, table := range []string{"af_data_saved_query_snapshots", "af_data_saved_queries"} {
				stmt := h.platformBind("DELETE FROM " + table + " WHERE tenant_id IN (?,?)")
				if _, err := db.ExecContext(ctx, stmt, q.tenant, q.other); err != nil {
					t.Errorf("clean snapshot queue fixture in %s: %T", table, err)
				}
			}
		})
		if err := db.QueryRowContext(t.Context(), "SELECT "+h.platformNow()).Scan(&q.now); err != nil {
			t.Fatalf("read platform clock: %T", err)
		}
		for _, tenant := range []string{q.tenant, q.other} {
			q.exec(t, `INSERT INTO af_data_saved_queries
				(tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at,share_group_id)
				VALUES (?,?,?,?,?,?,?,?,?,?)`, tenant, q.owner, q.template, "queue", []byte(nameKey("queue")),
				`{"name":"queue"}`, q.etag, q.now, q.now, c.NewID())
		}
		return q
	}
	transient := errors.New("temporary session service failure")

	t.Run("SkipLocked", func(t *testing.T) {
		q := newQueue(t)
		first, second := c.NewID(), c.NewID()
		live := q.now.Add(time.Hour)
		firstFP := q.enqueue(t, q.tenant, first, q.now.Add(-2*time.Hour), live)
		secondFP := q.enqueue(t, q.tenant, second, q.now.Add(-time.Hour), live)
		q.enqueue(t, q.other, second, q.now.Add(-3*time.Hour), live)
		other := q.state(t, q.other, second)
		initial := q.state(t, q.tenant, first)

		// Hold a real row lock, not a committed lease. The first worker must
		// reach capture for the second row before this lock is released.
		lock, err := db.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Rollback()
		var id string
		const selectFirst = "SELECT config_id FROM af_data_saved_query_snapshots WHERE " + snapshotKey + " FOR UPDATE"
		if err := lock.QueryRowContext(t.Context(), h.platformBind(selectFirst), q.tenant, first, q.template).Scan(&id); err != nil {
			t.Fatalf("lock earliest subscription: %T", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		entered := make(chan c.SessionCheck, 1)
		resume, done := make(chan struct{}), make(chan struct{})
		worker := &handler{cfg: Config{Engine: engine, SessionChecker: savedQueryTestSession(func(ctx context.Context, check c.SessionCheck) (c.Session, error) {
			select {
			case entered <- check:
			case <-ctx.Done():
				return c.Session{}, ctx.Err()
			}
			select {
			case <-resume:
				return c.Session{}, transient
			case <-ctx.Done():
				return c.Session{}, ctx.Err()
			}
		})}}
		var workerErr error
		go func() {
			defer close(done)
			workerErr = worker.refreshSnapshotBatch(ctx, q.tenant)
		}()
		defer func() {
			cancel()
			<-done
		}()
		select {
		case check := <-entered:
			if check.Method != http.MethodGet || check.SessionFingerprint != secondFP {
				t.Fatal("worker did not claim the unlocked subscription")
			}
		case <-done:
			t.Fatalf("worker returned before claiming the unlocked subscription: %T", workerErr)
		case <-ctx.Done():
			t.Fatal("worker waited for the locked subscription")
		}
		claimed := q.state(t, q.tenant, second)
		if !claimed.lease.Valid || claimed.lease.String == "" || !claimed.due.After(q.now) || q.state(t, q.tenant, first) != initial {
			t.Fatal("expected only the second subscription to have a live lease")
		}
		if err := lock.Rollback(); err != nil {
			t.Fatal(err)
		}
		// The other worker must claim the first row while capture is in flight.
		checks := 0
		q.run(t, func(_ context.Context, check c.SessionCheck) (c.Session, error) {
			checks++
			if check.Method != http.MethodGet || check.SessionFingerprint != firstFP {
				t.Fatal("second worker claimed the wrong subscription")
			}
			return c.Session{}, transient
		})
		q.checkRetry(t, first)
		if checks != 1 || q.state(t, q.tenant, second) != claimed {
			t.Fatal("concurrent refresh disturbed the active lease")
		}
		close(resume)
		<-done
		if workerErr != nil {
			t.Fatalf("finish concurrent refresh: %T", workerErr)
		}
		q.checkRetry(t, second)
		if q.state(t, q.other, second) != other {
			t.Fatal("worker changed another tenant's earlier subscription")
		}
	})

	t.Run("LockedExpiry", func(t *testing.T) {
		q := newQueue(t)
		locked, expired, active := c.NewID(), c.NewID(), c.NewID()
		due := q.now.Add(-4 * time.Hour)
		q.enqueue(t, q.tenant, locked, due, q.now.Add(-2*time.Hour))
		q.enqueue(t, q.tenant, expired, due, q.now.Add(-time.Hour))
		activeFP := q.enqueue(t, q.tenant, active, q.now.Add(-time.Hour), q.now.Add(time.Hour))
		q.enqueue(t, q.other, expired, due, q.now.Add(-3*time.Hour))
		q.enqueue(t, q.other, active, due, q.now.Add(time.Hour))
		initial := q.state(t, q.tenant, locked)
		otherExpired, otherActive := q.state(t, q.other, expired), q.state(t, q.other, active)

		// Keep the earliest expiry locked throughout the first bounded batch.
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		lock, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Rollback()
		var id string
		const subscription = "SELECT config_id FROM af_data_saved_query_snapshots WHERE " + snapshotKey
		if err := lock.QueryRowContext(ctx, h.platformBind(subscription+" FOR UPDATE"), q.tenant, locked, q.template).Scan(&id); err != nil {
			t.Fatalf("lock expired subscription: %T", err)
		}
		checkPurged := func(user string) {
			t.Helper()
			err := db.QueryRowContext(ctx, h.platformBind(subscription), q.tenant, user, q.template).Scan(&id)
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("expected expired subscription to be purged: %T", err)
			}
		}
		checks := 0
		check := func(_ context.Context, session c.SessionCheck) (c.Session, error) {
			checks++
			if session.Method != http.MethodGet || session.SessionFingerprint != activeFP {
				t.Fatal("worker claimed an expired subscription or crossed tenant boundary")
			}
			return c.Session{}, transient
		}
		q.run(t, check)
		checkPurged(expired)
		if checks != 1 || q.state(t, q.tenant, locked) != initial {
			t.Fatal("worker did not process just the active subscription while expiry was locked")
		}
		q.checkRetry(t, active)
		retry := q.state(t, q.tenant, active)

		if err := lock.Rollback(); err != nil {
			t.Fatal(err)
		}
		q.run(t, check)
		checkPurged(locked)
		if checks != 1 || q.state(t, q.tenant, active) != retry {
			t.Fatal("purging the unlocked subscription disturbed the pending retry")
		}
		if q.state(t, q.other, expired) != otherExpired || q.state(t, q.other, active) != otherActive {
			t.Fatal("expiry cleanup or refresh changed another tenant's subscription")
		}
	})

	t.Run("BoundedPurge", func(t *testing.T) {
		q := newQueue(t)
		subject := c.NewID()
		q.enqueue(t, q.other, subject, q.now.Add(-4*time.Hour), q.now.Add(-3*time.Hour))
		other := q.state(t, q.other, subject)
		// The purge must include tenant_id when matching the selected keys.
		q.enqueue(t, q.tenant, subject, q.now.Add(-2*time.Hour), q.now.Add(-90*time.Minute))
		for range 64 {
			q.enqueue(t, q.tenant, c.NewID(), q.now.Add(-2*time.Hour), q.now.Add(-time.Hour))
		}
		for _, want := range []int{33, 1, 0} {
			q.run(t, func(context.Context, c.SessionCheck) (c.Session, error) {
				t.Fatal("expired subscriptions must never be captured")
				return c.Session{}, transient
			})
			var count int
			query := h.platformBind("SELECT COUNT(*) FROM af_data_saved_query_snapshots WHERE tenant_id=?")
			if err := db.QueryRowContext(t.Context(), query, q.tenant).Scan(&count); err != nil || count != want {
				t.Fatalf("remaining subscriptions = %d, want %d (%T)", count, want, err)
			}
			if q.state(t, q.other, subject) != other {
				t.Fatal("purge crossed tenant boundary")
			}
		}
	})

	t.Run("CorruptParameters", func(t *testing.T) {
		q := newQueue(t)
		bad, next := c.NewID(), c.NewID()
		live := q.now.Add(time.Hour)
		q.enqueue(t, q.tenant, bad, q.now.Add(-2*time.Hour), live)
		nextFP := q.enqueue(t, q.tenant, next, q.now.Add(-time.Hour), live)
		q.enqueue(t, q.other, bad, q.now.Add(-3*time.Hour), live)
		other := q.state(t, q.other, bad)
		q.exec(t, "UPDATE af_data_saved_query_snapshots SET params=?,lease_id=? WHERE "+snapshotKey,
			[]byte(`{"broken":`), c.NewID(), q.tenant, bad, q.template)
		checks := 0
		check := func(_ context.Context, session c.SessionCheck) (c.Session, error) {
			checks++
			if session.Method != http.MethodGet || session.SessionFingerprint != nextFP {
				t.Fatal("invalid parameters reached the session checker")
			}
			return c.Session{}, transient
		}
		q.run(t, check)
		q.checkRetry(t, bad)
		retry := q.state(t, q.tenant, bad)
		q.run(t, check)
		if checks != 1 || q.state(t, q.tenant, bad) != retry {
			t.Fatal("corrupt subscription blocked the next job or retried before its due time")
		}
		q.checkRetry(t, next)
		if q.state(t, q.other, bad) != other {
			t.Fatal("handling corrupt parameters changed another tenant's subscription")
		}
	})
}
