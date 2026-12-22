package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func TestMySQLManagedCSVImports(t *testing.T) {
	testManagedCSVImports(t, "mysql")
}

func TestPostgreSQLManagedCSVImports(t *testing.T) {
	testManagedCSVImports(t, "postgresql")
}

type managedCSVJob struct {
	t                                    *testing.T
	cfg                                  Config
	app                                  http.Handler
	id, tenant, owner                    string
	original, replacement, other, cookie string
	revoked                              bool
	input                                c.CSVImportRequest
}

func newManagedCSVJob(t *testing.T, engine *storage.Engine) *managedCSVJob {
	t.Helper()
	d := testDefinition()
	d.TenantID, d.ID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	d.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "编码唯一", FieldIDs: []string{testFieldCode}, Unique: true}}
	createManagedReadTable(t, engine, d)
	f := &managedCSVJob{
		t: t, id: c.NewID(), tenant: d.TenantID, owner: c.NewID(),
		original: digest(c.NewID()), replacement: digest(c.NewID()), other: digest(c.NewID()),
		input: c.CSVImportRequest{SchemaID: d.ID, ETag: digest(d)},
	}
	f.cookie = f.original
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_csv_imports", "af_data_csv_import_owners", "af_data_transaction_receipts", "af_data_outbox", "af_data_record_history"} {
			stmt := sourceBind(engine.Capabilities().Driver, "DELETE FROM "+table+" WHERE tenant_id=?")
			if _, err := engine.DB().ExecContext(ctx, stmt, f.tenant); err != nil {
				t.Errorf("could not clean up %s", table)
			}
		}
	})

	meta := newTransactionLinkFixture(t)
	meta.p = c.Principal{TenantID: f.tenant, Subject: f.owner}
	meta.definitions = map[string]c.CurrentDefinition{d.ID: {Definition: d, ETag: f.input.ETag, Status: "active"}}
	f.cfg = Config{Engine: engine, MetadataURL: meta.h.cfg.MetadataURL, HTTPClient: meta.h.client, ServiceToken: c.NewID()}
	f.cfg.Authorizer = authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		allow := p.TenantID == f.tenant && p.Subject == f.owner && req.ResourceID == d.ID
		return c.Decision{Allow: allow, State: "csv", ReadFields: []string{"*"}, WriteFields: []string{"*"}}, nil
	})
	session := c.Session{User: c.User{ID: f.owner, TenantID: f.tenant, Enabled: true}, ExpiresAt: time.Now().Add(time.Hour).Unix()}
	denied := &platform.AccessError{Status: 401, Code: "unauthenticated"}
	// Worker, resume and repair must recheck the submitting session even
	// when the same account is using another browser session.
	f.cfg.SessionChecker = csvTestSessionChecker(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		if check.Method != "GET" || check.Token != "" || check.SessionFingerprint != sessionFingerprint(f.original) {
			t.Error("expected an internal check of the original CSV session fingerprint")
			return c.Session{}, denied
		}
		if f.revoked {
			return c.Session{}, denied
		}
		return session, nil
	})
	otherUser := c.NewID()
	browser := csvTestSessionChecker(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		active := session
		switch {
		case check.Token == f.original && !f.revoked, check.Token == f.replacement:
		case check.Token == f.other:
			active.User.ID = otherUser
		default:
			return c.Session{}, denied
		}
		active.CSRFToken = digest(check.Token)
		return active, nil
	})
	f.app = ProtectResources(platform.ProtectSessionRoutes(f.cfg.ServiceToken, false, browser, NewHandler(f.cfg)))
	return f
}

func (f *managedCSVJob) call(method, suffix string, body any, want int) *httptest.ResponseRecorder {
	f.t.Helper()
	var payload []byte
	if body != nil {
		payload = mustMutationJSON(f.t, body)
	}
	const origin = "http://workbench.test"
	r := httptest.NewRequestWithContext(f.t.Context(), method, origin+"/data/csv-imports"+suffix, bytes.NewReader(payload))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", origin)
	r.Header.Set("X-CSRF-Token", digest(f.cookie))
	r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: f.cookie})
	if method == "POST" {
		r.Header.Set("Idempotency-Key", f.id)
	}
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	if w.Code != want {
		var failure c.Error
		_ = json.Unmarshal(w.Body.Bytes(), &failure)
		f.t.Fatalf("CSV %s %s returned HTTP %d (%s), want %d", method, suffix, w.Code, failure.Code, want)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatal("CSV response must not be cached")
	}
	return w
}

func (f *managedCSVJob) chunk(codes ...string) []c.TransactionOperation {
	rows := make([]c.TransactionOperation, len(codes))
	for i, code := range codes {
		rows[i] = transactionCreate(f.input.SchemaID, strconv.Itoa(i+1), code)
		rows[i].SchemaETag = f.input.ETag
	}
	return rows
}

func (f *managedCSVJob) submit(chunks ...[]c.TransactionOperation) {
	f.t.Helper()
	f.input.Chunks = chunks
	job := mutationDecode[c.CSVImportStatus](f.t, f.call("POST", "", f.input, 202))
	if job.ID != f.id || job.Status != "queued" || job.Completed != 0 || job.Total != len(chunks) || job.Error != nil {
		f.t.Fatal("incorrect CSV acceptance")
	}
	const query = `SELECT fingerprint,chunk_data IS NOT NULL FROM af_data_csv_imports
		WHERE tenant_id=? AND subject_id=? AND id=?`
	var fingerprint string
	var hasInput bool
	err := f.cfg.Engine.DB().QueryRowContext(f.t.Context(), sourceBind(f.cfg.Engine.Capabilities().Driver, query), f.tenant, f.owner, f.id).Scan(&fingerprint, &hasInput)
	if err != nil || !hasInput || fingerprint != sessionFingerprint(f.original) {
		f.t.Fatal("CSV input or original session fingerprint was not persisted")
	}
}

func (f *managedCSVJob) step() {
	f.t.Helper()
	// Reconstruct the worker every time so no step depends on process memory.
	ctx, cancel := context.WithTimeout(f.t.Context(), 20*time.Second)
	defer cancel()
	h := newDataHandler(f.cfg)
	var foreign bool
	if err := f.cfg.Engine.DB().QueryRowContext(ctx, h.platformBind("SELECT EXISTS(SELECT 1 FROM af_data_csv_imports WHERE tenant_id<>?)"), f.tenant).Scan(&foreign); err != nil || foreign {
		f.t.Fatal("refusing to process another tenant's CSV queue")
	}
	if err := h.processCSVImport(ctx); err != nil {
		f.t.Fatalf("CSV worker failed: %T, SQL state %s", err, postgresErrorCode(err))
	}
}

func (f *managedCSVJob) status(want string, completed int) c.CSVImportStatus {
	f.t.Helper()
	job := mutationDecode[c.CSVImportStatus](f.t, f.call("GET", "/"+f.id, nil, 200))
	if job.ID != f.id || job.Total != len(f.input.Chunks) || job.Status != want || job.Completed != completed || (job.Error != nil) != (want == "failed") {
		f.t.Fatalf("CSV status %s at chunk %d, want %s at %d", job.Status, job.Completed, want, completed)
	}
	if want == "succeeded" || want == "expired" || want == "canceled" {
		var cleared bool
		const query = `SELECT chunk_data IS NULL AND fingerprint='' AND error_json IS NULL AND mapped_pending=''
			FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?`
		if err := f.cfg.Engine.DB().QueryRowContext(f.t.Context(), sourceBind(f.cfg.Engine.Capabilities().Driver, query), f.tenant, f.owner, f.id).Scan(&cleared); err != nil || !cleared {
			f.t.Fatal("terminal CSV task retained input, error or session state")
		}
	}
	return job
}

func (f *managedCSVJob) effects(receipts int, codes ...string) {
	f.t.Helper()
	db, driver := f.cfg.Engine.DB(), f.cfg.Engine.Capabilities().Driver
	for table, want := range map[string]int{"af_data_record_history": len(codes), "af_data_outbox": len(codes), "af_data_transaction_receipts": receipts} {
		var got int
		if err := db.QueryRowContext(f.t.Context(), sourceBind(driver, "SELECT COUNT(*) FROM "+table+" WHERE tenant_id=?"), f.tenant).Scan(&got); err != nil || got != want {
			f.t.Fatalf("CSV %s count %d, want %d (%T)", table, got, want, err)
		}
	}
	query := "SELECT " + quote(columnName(testFieldCode)) + " FROM " + quote(tableName(f.input.SchemaID)) + " WHERE tenant_id=? ORDER BY 1"
	rows, err := db.QueryContext(f.t.Context(), managedSQL(query, driver == "postgresql"), f.tenant)
	if err != nil {
		f.t.Fatalf("read CSV records: %T", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			f.t.Fatalf("scan CSV record: %T", err)
		}
		got = append(got, code)
	}
	if rows.Err() != nil || !slices.Equal(got, codes) {
		f.t.Fatal("unexpected committed CSV records")
	}
}

func testManagedCSVImports(t *testing.T, driver string) {
	// processCSVImport scans and expires jobs across tenants. A DSN by itself
	// must never opt a shared platform database into this suite.
	if os.Getenv("DATA_TEST_CSV_WORKER") != "1" {
		t.Skip("requires DATA_TEST_CSV_WORKER=1 and a dedicated disposable database")
	}
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	var occupied bool
	if err := engine.DB().QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM af_data_csv_imports)").Scan(&occupied); err != nil || occupied {
		t.Fatal("refusing to run the global CSV worker without an empty queue")
	}

	t.Run("ReplayAndProgress", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.submit(f.chunk("A"), f.chunk("B", "C"))
		list := "?schemaId=" + f.input.SchemaID
		f.cookie = f.other
		f.call("GET", "/"+f.id, nil, 404)
		if jobs := mutationDecode[[]c.CSVImportSummary](t, f.call("GET", list, nil, 200)); len(jobs) != 0 {
			t.Fatal("another user saw the import")
		}
		f.cookie = f.original
		changed := f.input
		changed.Chunks = [][]c.TransactionOperation{f.chunk("D")}
		if failure := mutationDecode[c.Error](t, f.call("POST", "", changed, 409)); failure.Code != "idempotency_conflict" {
			t.Fatal("job key reused for a different request")
		}
		for i, state := range []string{"queued", "queued", "succeeded"} {
			job := f.status(state, i)
			replay := mutationDecode[c.CSVImportStatus](t, f.call("POST", "", f.input, 202))
			if replay.ID != job.ID || replay.Status != state || replay.Completed != i || replay.Total != 2 {
				t.Fatal("replay did not recover the original job and progress")
			}
			jobs := mutationDecode[[]c.CSVImportSummary](t, f.call("GET", list, nil, 200))
			if len(jobs) != 1 || jobs[0].ID != job.ID || jobs[0].SchemaID != f.input.SchemaID || jobs[0].Completed != i || jobs[0].Status != state {
				t.Fatal("list and detail disagree after replay")
			}
			f.step()
			if i == 0 {
				f.effects(1, "A")
			} else {
				f.effects(2, "A", "B", "C")
			}
		}
	})

	t.Run("PauseResume", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.submit(f.chunk("A"), f.chunk("B"))
		f.step()
		path := "/" + f.id + "/pause"
		pause := c.CSVImportPause{Paused: true}
		for range 2 {
			f.call("PUT", path, pause, 200)
		}
		f.step()
		paused := f.status("paused", 1)
		if paused.ControlRevision != 1 || paused.Revision != 0 {
			t.Fatal("pause replay changed the wrong revision")
		}
		f.effects(1, "A")
		resume := c.CSVImportPause{ControlRevision: paused.ControlRevision}
		for range 2 {
			f.call("PUT", path, resume, 200)
		}
		f.call("PUT", path, pause, 409)
		if resumed := f.status("queued", 1); resumed.ControlRevision != 2 || resumed.Revision != 0 {
			t.Fatal("resume replay changed the wrong revision")
		}
		f.step()
		f.status("succeeded", 2)
		f.effects(2, "A", "B")
	})

	t.Run("RepairFailedChunk", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.submit(f.chunk("A"), f.chunk("B", "A"))
		f.step()
		f.step()
		if failed := f.status("failed", 1); failed.Error.Code != "constraint_conflict" || failed.Revision != 0 {
			t.Fatal("expected a unique conflict in the second chunk")
		}
		f.effects(2, "A")
		path := "/" + f.id + "/failed-chunk"
		repair := mutationDecode[c.CSVImportRepair](t, f.call("GET", path, nil, 200))
		if repair.SchemaID != f.input.SchemaID || repair.ETag != f.input.ETag || !repair.CanSkipRows ||
			repair.Revision != 0 || !slices.Equal(repair.ClientKeys, []string{"1", "2"}) {
			t.Fatal("incorrect failed chunk metadata")
		}
		fix := c.CSVImportCorrection{Revision: repair.Revision, Chunk: f.chunk("B", "C")}
		f.call("PUT", path, fix, 200)
		f.call("PUT", path, fix, 409)
		if corrected := f.status("queued", 1); corrected.Revision != 1 || corrected.ControlRevision != 0 {
			t.Fatal("correction did not advance only the input revision")
		}
		f.step()
		f.status("succeeded", 2)
		f.effects(3, "A", "B", "C")
	})

	t.Run("SkipFailedRows", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.submit(f.chunk("A"), f.chunk("A", "B"), f.chunk("A"))
		f.step()
		f.step()
		f.status("failed", 1)
		path := "/" + f.id + "/failed-chunk"
		skip := c.CSVImportCorrection{SkipClientKeys: []string{"1"}}
		f.call("PUT", path, skip, 200)
		f.step()
		f.status("queued", 2)
		f.step()
		f.status("failed", 2)
		f.call("PUT", path, skip, 409)
		skip.Revision = 1
		f.call("PUT", path, skip, 200)
		done := f.status("succeeded", 3)
		want := []c.CSVImportSkippedRow{{Chunk: 2, ClientKey: "1"}, {Chunk: 3, ClientKey: "1"}}
		if done.Revision != 2 || done.SkippedRows != 2 || !slices.Equal(done.Skipped, want) {
			t.Fatal("lost original row identities after partial and full chunk skips")
		}
		jobs := mutationDecode[[]c.CSVImportSummary](t, f.call("GET", "?schemaId="+f.input.SchemaID, nil, 200))
		if len(jobs) != 1 || jobs[0].SkippedRows != 2 || jobs[0].Skipped != nil {
			t.Fatal("import list must show only the skipped count")
		}
		f.effects(4, "A", "B")
	})

	t.Run("CancelDuringCommit", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.submit(f.chunk("A"), f.chunk("B"))
		f.step()
		// Cancel from a separate browser request after the row write but
		// before the worker advances progress in that same transaction.
		checker := f.cfg.SessionChecker
		checks := 0
		f.cfg.SessionChecker = csvTestSessionChecker(func(ctx context.Context, check c.SessionCheck) (c.Session, error) {
			checks++
			if checks == 2 {
				f.call("DELETE", "/"+f.id, nil, 200)
			}
			return checker.CheckSession(ctx, check)
		})
		f.step()
		if checks != 2 {
			t.Fatalf("expected two session checks for the canceled chunk, got %d", checks)
		}
		f.status("canceled", 1)
		f.effects(1, "A")
	})

	t.Run("Expiry", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.submit(f.chunk("A"))
		path := "/" + f.id + "/pause"
		f.call("PUT", path, c.CSVImportPause{Paused: true}, 200)
		paused := f.status("paused", 0)
		stmt := "UPDATE af_data_csv_imports SET expires_at=" + managedNow(driver == "postgresql") + " WHERE tenant_id=? AND subject_id=? AND id=?"
		if _, err := engine.DB().ExecContext(t.Context(), sourceBind(driver, stmt), f.tenant, f.owner, f.id); err != nil {
			t.Fatalf("expire CSV fixture: %T", err)
		}
		f.call("PUT", path, c.CSVImportPause{ControlRevision: paused.ControlRevision}, 409)
		f.step()
		f.status("expired", 0)
		f.effects(0)
	})

	t.Run("SessionRetry", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.submit(f.chunk("A"))
		checker := f.cfg.SessionChecker
		f.cfg.SessionChecker = csvTestSessionChecker(func(context.Context, c.SessionCheck) (c.Session, error) {
			return c.Session{}, &platform.AccessError{Status: 503, Code: "identity_unavailable"}
		})
		f.step()
		f.status("queued", 0)
		f.effects(0)
		// Make the deferred job due using the database clock, without sleeping.
		now := managedNow(driver == "postgresql")
		stmt := "UPDATE af_data_csv_imports SET retry_at=" + now + " WHERE tenant_id=? AND subject_id=? AND id=? AND retry_at>" + now
		result, err := engine.DB().ExecContext(t.Context(), sourceBind(driver, stmt), f.tenant, f.owner, f.id)
		if err != nil {
			t.Fatalf("reschedule CSV fixture: %T", err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatal("identity outage did not defer the pending chunk")
		}
		f.cfg.SessionChecker = checker
		f.step()
		f.status("succeeded", 1)
		f.effects(1, "A")
	})

	t.Run("SessionRevocation", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.submit(f.chunk("A"), f.chunk("B"))
		f.step()
		f.revoked = true
		f.call("GET", "/"+f.id, nil, 401)
		// A fresh login can see the job, but replay cannot replace the
		// session that authorized its background writes.
		f.cookie = f.replacement
		f.call("POST", "", f.input, 202)
		f.step()
		if failed := f.status("failed", 1); failed.Error.Code != "import_session_changed" {
			t.Fatal("worker did not enforce the original session")
		}
		f.call("PUT", "/"+f.id+"/failed-chunk", c.CSVImportCorrection{SkipClientKeys: []string{"1"}}, 409)
		f.call("DELETE", "/"+f.id, nil, 200)
		f.status("canceled", 1)
		f.effects(1, "A")
	})
}
