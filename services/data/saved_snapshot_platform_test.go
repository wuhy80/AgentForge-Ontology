package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLSavedSnapshotStore(t *testing.T) {
	testSavedSnapshotStore(t, "mysql")
}

func TestPostgreSQLSavedSnapshotStore(t *testing.T) {
	testSavedSnapshotStore(t, "postgresql")
}

// Only platform tables are needed. Successful captures are supplied at the
// persistence boundary. Failed captures stop at session or group validation.
func testSavedSnapshotStore(t *testing.T, driver string) {
	engine := savedPlatformTestEngine(t, driver)
	ctx := t.Context()
	db := engine.DB()
	tenant, owner, template := "snapshot-"+c.NewID(), c.NewID(), c.NewID()
	p := c.Principal{TenantID: tenant, Subject: c.NewID()}
	group := c.SessionGroup{ID: c.NewID()}
	etag, fingerprint := digest(c.NewID()), digest(c.NewID())
	session := c.Session{User: c.User{ID: p.Subject, TenantID: tenant, Enabled: true, SessionGroups: []c.SessionGroup{group}}, ExpiresAt: time.Now().Add(time.Hour).Unix()}
	var sessionErr error
	checks := 0
	h := &handler{cfg: Config{Engine: engine, SessionChecker: savedQueryTestSession(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		checks++
		if check.Method != http.MethodGet || check.SessionFingerprint != fingerprint {
			t.Fatal("worker did not recheck the original session")
		}
		return session, sessionErr
	})}}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_saved_query_snapshots", "af_data_saved_queries", "af_data_saved_query_owners"} {
			if _, err := db.ExecContext(cleanup, h.platformBind("DELETE FROM "+table+" WHERE tenant_id=?"), tenant); err != nil {
				t.Errorf("clean up snapshot fixture: %T", err)
			}
		}
	})
	exec := func(statement string, args ...any) {
		t.Helper()
		result, err := db.ExecContext(ctx, h.platformBind(statement), args...)
		if err != nil {
			t.Fatalf("write snapshot fixture: %T", err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatal("snapshot fixture expected one affected row")
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	input := c.SavedQueryInput{Name: "snapshot"}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal("encode template")
	}
	exec(`INSERT INTO af_data_saved_queries
		(tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at,share_group_id)
		VALUES (?,?,?,?,?,?,?,?,?,?)`, tenant, owner, template, input.Name, []byte(nameKey(input.Name)), string(body), etag, now, now, group.ID)
	job := snapshotJob{p: p, templateID: template, templateETag: etag, fingerprint: fingerprint,
		params: map[string]json.RawMessage{"arg": json.RawMessage(`"参数"`)}}
	if saved, _, err := h.snapshotTemplate(ctx, p, template, etag, fingerprint); err != nil || saved.ID != template || !saved.Shared || saved.GroupID != group.ID {
		t.Fatal("shared template lookup failed")
	}
	payload := []byte(`{"asOf":"2026-12-01T00:00:00Z","data":[],"fields":[]}`)
	store := func(interval int, expiry time.Time) {
		t.Helper()
		if err := h.storeSnapshot(ctx, &job, interval, payload, expiry); err != nil {
			t.Fatalf("store snapshot: %T", err)
		}
	}
	load := func() (snapshotJob, []byte) {
		t.Helper()
		got := snapshotJob{p: p, templateID: template}
		data, err := h.loadSnapshot(ctx, &got, true)
		if err != nil || got.info.ID != job.info.ID || got.templateETag != etag || got.fingerprint != fingerprint ||
			!bytes.Equal(got.params["arg"], job.params["arg"]) {
			t.Fatal("snapshot identity or parameters did not round-trip")
		}
		return got, data
	}
	timing := func(t *testing.T) (sql.NullTime, sql.NullString) {
		t.Helper()
		var due sql.NullTime
		var lease sql.NullString
		if err := db.QueryRowContext(ctx, h.platformBind("SELECT due_at,lease_id FROM af_data_saved_query_snapshots WHERE "+snapshotKey), tenant, p.Subject, template).Scan(&due, &lease); err != nil {
			t.Fatalf("read snapshot timing: %T", err)
		}
		return due, lease
	}
	checkNext := func(interval time.Duration) {
		t.Helper()
		got, _ := load()
		due, lease := timing(t)
		if !due.Valid || lease.Valid || due.Time.Sub(got.info.CheckedAt) != interval {
			t.Fatal("unexpected next refresh or retained lease")
		}
	}
	run := func() {
		t.Helper()
		if err := h.refreshSnapshotBatch(ctx, tenant); err != nil {
			t.Fatalf("refresh tenant snapshot: %T", err)
		}
	}
	forceDue := func(t *testing.T) {
		t.Helper()
		if _, err := db.ExecContext(ctx, h.platformBind("UPDATE af_data_saved_query_snapshots SET due_at=? WHERE "+snapshotKey), now.Add(-time.Hour), tenant, p.Subject, template); err != nil {
			t.Fatal("mark snapshot due")
		}
	}
	assertMissing := func(principal c.Principal) {
		t.Helper()
		if _, err := h.loadSnapshot(ctx, &snapshotJob{p: principal, templateID: template}, false); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("unexpected visible snapshot")
		}
	}

	assertRemoved := func() {
		t.Helper()
		assertMissing(p)
		var count int
		if err := db.QueryRowContext(ctx, h.platformBind("SELECT COUNT(*) FROM af_data_saved_query_snapshots WHERE "+snapshotKey), tenant, p.Subject, template).Scan(&count); err != nil || count != 0 {
			t.Fatal("revoked subscription was not removed")
		}
	}

	store(1, now.Add(48*time.Hour))
	initial, data := load()
	if !bytes.Equal(data, payload) || initial.info.Failed || initial.info.ResultRevision != 1 || initial.info.IntervalMinutes != 1 ||
		!initial.info.CheckedAt.Equal(job.info.CheckedAt) || initial.info.ExpiresAt.Sub(initial.info.CheckedAt) != 24*time.Hour {
		t.Fatal("snapshot defaults or lifetime changed")
	}
	checkNext(time.Minute)
	assertMissing(c.Principal{TenantID: tenant, Subject: owner})
	assertMissing(c.Principal{TenantID: tenant + "-other", Subject: p.Subject})
	duplicate := job
	if err := h.storeSnapshot(ctx, &duplicate, 1, payload, now.Add(time.Hour)); err == nil {
		t.Fatal("duplicate snapshot accepted")
	} else {
		w := httptest.NewRecorder()
		writeError(w, err)
		if w.Code != http.StatusConflict {
			t.Fatal("duplicate snapshot should report a conflict")
		}
	}
	stale := job
	stale.templateETag = digest(c.NewID())
	var denial *apiError
	if err := h.storeSnapshot(ctx, &stale, 1, payload, now.Add(time.Hour)); !errors.As(err, &denial) || denial.status != 404 {
		t.Fatal("stale template accepted")
	}

	// Complete an acquired lease without executing a business query.
	finish := func(result []byte, failure error) {
		t.Helper()
		if err := h.finishSnapshotRefresh(ctx, job, result, failure); err != nil {
			t.Fatalf("finish snapshot refresh: %T", err)
		}
	}
	lease := func() {
		t.Helper()
		job.lease = c.NewID()
		exec("UPDATE af_data_saved_query_snapshots SET lease_id=? WHERE "+snapshotKey, job.lease, tenant, p.Subject, template)
	}
	lease()
	finish([]byte(`{"asOf":"2026-12-01T01:00:00Z","data":[],"fields":[]}`), nil)
	if got, _ := load(); got.info.ResultRevision != 1 {
		t.Fatal("observation alone changed the revision")
	}
	lease()
	changed := []byte(`{"data":[],"fields":[],"rowMode":true}`)
	finish(changed, nil)
	if got, raw := load(); got.info.ResultRevision != 2 || got.info.Failed || !bytes.Equal(raw, changed) {
		t.Fatal("changed result was not persisted")
	}
	checkNext(time.Minute)
	finish(nil, problem(403, "revoked", ""))
	load()

	// A second worker cannot claim the same live lease. Force that lease
	// due to simulate recovery, then finish the old worker last. Its denial
	// must not delete the new worker's result or its retry schedule.
	t.Run("worker lease takeover", func(t *testing.T) {
		forceDue(t)
		before := checks
		sessionErr = errors.New("temporary session failure")
		worker := &handler{cfg: Config{Engine: engine, SessionChecker: savedQueryTestSession(func(context.Context, c.SessionCheck) (c.Session, error) {
			due, claim := timing(t)
			if !claim.Valid || !due.Valid || due.Time.Before(time.Now().Add(30*time.Second)) {
				return c.Session{}, errors.New("missing claim")
			}
			if err := h.refreshSnapshotBatch(ctx, tenant); err != nil || checks != before {
				t.Fatal("another worker reclaimed a live lease")
			}
			forceDue(t)
			if err := h.refreshSnapshotBatch(ctx, tenant); err != nil || checks != before+1 {
				t.Fatal("expired lease was not reclaimed")
			}
			return c.Session{}, &platform.AccessError{Status: http.StatusUnauthorized}
		})}}
		if err := worker.refreshSnapshotBatch(ctx, tenant); err != nil || checks != before+1 {
			t.Fatal("stale worker completion failed")
		}
		var failed bool
		var lease sql.NullString
		var next time.Time
		if err := db.QueryRowContext(ctx, h.platformBind("SELECT failed,lease_id,due_at FROM af_data_saved_query_snapshots WHERE "+snapshotKey), tenant, p.Subject, template).Scan(&failed, &lease, &next); err != nil || !failed || lease.Valid || !next.After(time.Now()) {
			t.Fatal("stale worker invalidated the new retry schedule")
		}
	})

	forceDue(t)
	sessionErr = errors.New("session service unavailable")
	before := checks
	run()
	failed, raw := load()
	if checks != before+1 || !failed.info.Failed || len(raw) != 0 || failed.info.ResultRevision != 2 {
		t.Fatal("transient failure did not clear the payload and preserve the revision")
	}
	checkNext(5 * time.Minute)
	run()
	if checks != before+1 {
		t.Fatal("refresh retried before its due time")
	}
	lease()
	finish(payload, nil)
	if got, raw := load(); got.info.Failed || got.info.ResultRevision != 3 || !bytes.Equal(raw, payload) {
		t.Fatal("successful refresh did not recover from failure")
	}
	forceDue(t)
	sessionErr = nil
	session.User.SessionGroups = nil
	run()
	assertRemoved()

	// A longer interval must not be shortened to the retry floor.
	store(12, now.Add(time.Hour))
	forceDue(t)
	sessionErr = errors.New("temporary session failure")
	run()
	checkNext(12 * time.Minute)
	forceDue(t)
	sessionErr = &platform.AccessError{Status: http.StatusUnauthorized}
	run()
	assertRemoved()

	// Each pass removes at most 32 expired rows. Neither the remaining
	// expired rows nor the live manual snapshot may trigger a session check.
	store(0, now.Add(time.Hour))
	if due, lease := timing(t); due.Valid || lease.Valid {
		t.Fatal("manual snapshot was scheduled")
	}
	const expired = `INSERT INTO af_data_saved_query_snapshots
		(tenant_id,user_id,template_owner,template_id,template_etag,config_id,fingerprint,params,interval_minutes,payload,checked_at,due_at,expires_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`
	for i := 0; i < 33; i++ {
		exec(expired, tenant, c.NewID(), owner, template, etag, c.NewID(), fingerprint, []byte("{}"), 1, payload, now.Add(-2*time.Hour), now.Add(-time.Hour), now.Add(-time.Minute))
	}
	before = checks
	for _, want := range []int{2, 1} {
		run()
		var count int
		if err := db.QueryRowContext(ctx, h.platformBind("SELECT COUNT(*) FROM af_data_saved_query_snapshots WHERE tenant_id=?"), tenant).Scan(&count); err != nil || count != want || checks != before {
			t.Fatal("expired batch size or scheduling changed")
		}
		load()
	}
	exec("DELETE FROM af_data_saved_queries WHERE tenant_id=? AND user_id=? AND id=?", tenant, owner, template)
	assertMissing(p)
}
