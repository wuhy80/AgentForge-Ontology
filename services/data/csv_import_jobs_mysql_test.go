package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

type csvTestSessionChecker func(context.Context, c.SessionCheck) (c.Session, error)

func (check csvTestSessionChecker) CheckSession(ctx context.Context, input c.SessionCheck) (c.Session, error) {
	return check(ctx, input)
}

func TestMySQLCSVImportDurableProgress(t *testing.T) {
	f := newTransactionFixture(t)
	t.Cleanup(func() {
		for _, table := range []string{"af_data_csv_imports", "af_data_csv_import_owners"} {
			if _, err := f.engine.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", f.p.TenantID); err != nil {
				t.Error(err)
			}
		}
	})
	const path = "/data/csv-imports"
	token := strings.Repeat("a", 64)
	var revoked atomic.Bool
	cfg := f.core.cfg
	cfg.ImportAndSnapshotTenantID = f.p.TenantID
	cfg.SessionChecker = csvTestSessionChecker(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		if revoked.Load() || check.SessionFingerprint == "" || check.Token != "" || check.Method != http.MethodGet {
			return c.Session{}, &platform.AccessError{Status: 401}
		}
		return c.Session{User: c.User{ID: f.p.Subject, TenantID: f.p.TenantID, Enabled: true}, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	api := NewHandler(cfg)
	request := func(principal c.Principal, method, route, key string, body any, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, route, bytes.NewReader(mustMutationJSON(t, body)))
		r = r.WithContext(platform.WithPrincipal(r.Context(), principal))
		r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: token})
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if want != 0 && w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, route, w.Code, want, w.Body.String())
		}
		return w
	}
	call := func(principal c.Principal, method, route, key string, body any, want int) c.CSVImportStatus {
		t.Helper()
		w := request(principal, method, route, key, body, want)
		if want >= 400 {
			return c.CSVImportStatus{}
		}
		return mutationDecode[c.CSVImportStatus](t, w)
	}
	process := func() {
		t.Helper()
		// Each call reconstructs the worker, including the step after correction.
		worker := &handler{cfg: cfg, client: f.core.client}
		if err := worker.processCSVImport(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	create := func(key, code string) c.TransactionOperation {
		item := transactionCreate(f.second.Definition.ID, key, code)
		item.SchemaETag = f.second.ETag
		return item
	}
	input := c.CSVImportRequest{SchemaID: f.second.Definition.ID, ETag: f.second.ETag,
		Chunks: [][]c.TransactionOperation{{create("1", "ONE")}, {create("2", "TWO"), create("3", "ONE")}}}
	id := c.NewID()
	call(f.p, "POST", path, id, input, 202)
	call(f.p, "POST", path, id, input, 202)
	outside := f.p
	outside.Subject = c.NewID()
	call(outside, "GET", path+"/"+id, "", nil, 404)
	control := path + "/" + id + "/pause"
	pause := c.CSVImportPause{Paused: true}
	call(outside, "PUT", control, "", pause, 404)
	call(f.p, "PUT", control, "", map[string]any{"controlRevision": 0}, 422)
	call(f.p, "PUT", control, "", map[string]any{"paused": true}, 422)
	process()
	progress := call(f.p, "GET", path+"/"+id, "", nil, 200)
	if progress.Completed != 1 || progress.Status != "queued" {
		t.Fatalf("unexpected first progress: %+v", progress)
	}
	paused := call(f.p, "PUT", control, "", pause, 200)
	if paused.Status != "paused" || paused.Completed != 1 || paused.ControlRevision != 1 || paused.Revision != 0 {
		t.Fatalf("unexpected paused job: %+v", paused)
	}
	call(f.p, "PUT", control, "", pause, 200)
	process()
	if got := call(f.p, "GET", path+"/"+id, "", nil, 200); got.Status != "paused" || f.transactionCounts()[1] != 1 {
		t.Fatal("worker advanced paused job")
	}
	resume := c.CSVImportPause{ControlRevision: paused.ControlRevision}
	revoked.Store(true)
	call(f.p, "PUT", control, "", resume, 403)
	revoked.Store(false)
	f.policy["instance.create"] = c.Decision{}
	call(f.p, "PUT", control, "", resume, 403)
	delete(f.policy, "instance.create")
	old := f.second
	old.ETag = "changed"
	f.defs[input.SchemaID] = old
	call(f.p, "PUT", control, "", resume, 409)
	f.defs[input.SchemaID] = f.second
	call(f.p, "PUT", control, "", resume, 200)
	call(f.p, "PUT", control, "", resume, 200)
	call(f.p, "PUT", control, "", pause, 409)
	process()
	failed := call(f.p, "GET", path+"/"+id, "", nil, 200)
	if failed.Completed != 1 || failed.Status != "failed" || f.transactionCounts()[1] != 1 {
		t.Fatalf("failed chunk did not roll back: %+v", failed)
	}
	listPath := path + "?schemaId=" + input.SchemaID
	var jobs []c.CSVImportSummary
	if err := json.Unmarshal(request(f.p, "GET", listPath, "", nil, 200).Body.Bytes(), &jobs); err != nil || len(jobs) != 1 || jobs[0].ID != id || jobs[0].Completed != 1 {
		t.Fatalf("incorrect import history: %+v, %v", jobs, err)
	}
	if got := strings.TrimSpace(request(outside, "GET", listPath, "", nil, 200).Body.String()); got != "[]" {
		t.Fatalf("foreign user received import history: %s", got)
	}
	repairPath := path + "/" + id + "/failed-chunk"
	call(outside, "GET", repairPath, "", nil, 404)
	var repair c.CSVImportRepair
	if err := json.Unmarshal(request(f.p, "GET", repairPath, "", nil, 200).Body.Bytes(), &repair); err != nil || strings.Join(repair.ClientKeys, ",") != "2,3" || repair.Revision != failed.Revision || !repair.CanSkipRows {
		t.Fatalf("incorrect repair metadata: %+v, %v", repair, err)
	}
	correction := map[string]any{"revision": failed.Revision, "chunk": []c.TransactionOperation{create("2", "TWO"), create("3", "THREE")}}
	call(f.p, "PUT", path+"/"+id+"/failed-chunk", "", correction, 200)
	call(f.p, "PUT", path+"/"+id+"/failed-chunk", "", correction, 409)
	process()
	process()
	done := call(f.p, "GET", path+"/"+id, "", nil, 200)
	if done.Status != "succeeded" || done.Completed != 2 || f.transactionCounts()[1] != 3 {
		t.Fatalf("unexpected terminal progress: %+v", done)
	}
	var payload []byte
	if err := f.engine.DB().QueryRow("SELECT chunk_data FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?", f.p.TenantID, f.p.Subject, id).Scan(&payload); err != nil || payload != nil {
		t.Fatal("completed job kept its source rows")
	}
	input.Chunks = [][]c.TransactionOperation{{create("1", "FOUR")}, {create("2", "FIVE")}}
	id = c.NewID()
	call(f.p, "POST", path, id, input, 202)
	process()
	revoked.Store(true)
	process()
	failed = call(f.p, "GET", path+"/"+id, "", nil, 200)
	if failed.Status != "failed" || failed.Error == nil || failed.Error.Code != "import_session_changed" || f.transactionCounts()[1] != 4 {
		t.Fatalf("revocation did not stop later chunks: %+v", failed)
	}
	call(f.p, "PUT", path+"/"+id+"/failed-chunk", "", c.CSVImportCorrection{Revision: failed.Revision, SkipClientKeys: []string{"2"}}, 409)
	call(f.p, "DELETE", path+"/"+id, "", nil, 200)

	revoked.Store(false)
	id = c.NewID()
	input.Chunks = [][]c.TransactionOperation{{create("1", "SIX")}}
	call(f.p, "POST", path, id, input, 202)
	var checks int
	checker := cfg.SessionChecker
	cfg.SessionChecker = csvTestSessionChecker(func(ctx context.Context, check c.SessionCheck) (c.Session, error) {
		checks++
		if checks == 2 {
			call(f.p, "DELETE", path+"/"+id, "", nil, 200)
		}
		return checker.CheckSession(ctx, check)
	})
	process()
	canceled := call(f.p, "GET", path+"/"+id, "", nil, 200)
	if canceled.Status != "canceled" || canceled.Completed != 0 || f.transactionCounts()[1] != 4 {
		t.Fatalf("cancellation during write did not roll back current chunk: %+v", canceled)
	}

	cfg.SessionChecker = checker
	id = c.NewID()
	input.Chunks = [][]c.TransactionOperation{
		{create("first", "ONE")},
		{create("keep", "SIX"), create("skip", "TWO"), create("fix", "THREE")},
		{create("last", "ONE")},
	}
	taskPath := path + "/" + id
	repairPath = taskPath + "/failed-chunk"
	call(f.p, "POST", path, id, input, 202)
	process()
	skip := func(revision int, keys ...string) c.CSVImportCorrection {
		return c.CSVImportCorrection{Revision: revision, SkipClientKeys: keys}
	}
	first := skip(0, "first")
	for _, body := range []any{
		skip(0, "unknown"), skip(0, ""), map[string]any{"revision": 0, "skipClientKeys": []string{}},
		map[string]any{"skipClientKeys": first.SkipClientKeys},
		map[string]any{"revision": 0, "skipClientKeys": first.SkipClientKeys, "chunk": input.Chunks[0]},
	} {
		call(f.p, "PUT", repairPath, "", body, 422)
	}
	call(outside, "PUT", repairPath, "", first, 404)
	foreignTenant := f.p
	foreignTenant.TenantID = c.NewID()
	call(foreignTenant, "PUT", repairPath, "", first, 404)
	revoked.Store(true)
	call(f.p, "PUT", repairPath, "", first, 403)
	revoked.Store(false)
	f.policy["instance.create"] = c.Decision{}
	call(f.p, "PUT", repairPath, "", first, 403)
	delete(f.policy, "instance.create")
	changed := f.second
	changed.ETag = "changed"
	f.defs[input.SchemaID] = changed
	call(f.p, "PUT", repairPath, "", first, 409)
	f.defs[input.SchemaID] = f.second
	failed = call(f.p, "GET", taskPath, "", nil, 200)
	if failed.Status != "failed" || failed.Revision != 0 || failed.SkippedRows != 0 || failed.Completed != 0 {
		t.Fatalf("rejected requests changed job: %+v", failed)
	}
	next := call(f.p, "PUT", repairPath, "", first, 200)
	if next.Status != "queued" || next.Completed != 1 || next.SkippedRows != 1 || next.Revision != 1 {
		t.Fatalf("skipping entire nonterminal chunk: %+v", next)
	}
	process()
	call(f.p, "PUT", repairPath, "", skip(0, "skip"), 409)
	call(f.p, "PUT", repairPath, "", skip(1, "skip", "skip"), 422)
	start, responses := make(chan struct{}), make(chan int, 2)
	for range 2 {
		go func() {
			<-start
			responses <- request(f.p, "PUT", repairPath, "", skip(1, "skip"), 0).Code
		}()
	}
	close(start)
	codes := []int{<-responses, <-responses}
	slices.Sort(codes)
	if !slices.Equal(codes, []int{200, 409}) {
		t.Fatalf("concurrent skip responses: %v", codes)
	}
	process()
	repair = mutationDecode[c.CSVImportRepair](t, request(f.p, "GET", repairPath, "", nil, 200))
	if !slices.Equal(repair.ClientKeys, []string{"keep", "fix"}) || repair.Revision != 2 {
		t.Fatalf("unexpected remaining rows: %+v", repair)
	}
	call(f.p, "PUT", repairPath, "", c.CSVImportCorrection{Revision: 2, Chunk: []c.TransactionOperation{create("keep", "SIX"), create("fix", "SEVEN")}}, 200)
	process()
	process()
	done = call(f.p, "PUT", repairPath, "", skip(3, "last"), 200)
	expected := []c.CSVImportSkippedRow{{Chunk: 1, ClientKey: "first"}, {Chunk: 2, ClientKey: "skip"}, {Chunk: 3, ClientKey: "last"}}
	if done.Status != "succeeded" || done.Completed != 3 || done.Revision != 4 || !slices.Equal(done.Skipped, expected) || f.transactionCounts()[1] != 6 {
		t.Fatalf("unexpected terminal skip progress: %+v", done)
	}
	var cleared bool
	if err := f.engine.DB().QueryRow("SELECT chunk_data IS NULL AND fingerprint='' FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?", f.p.TenantID, f.p.Subject, id).Scan(&cleared); err != nil || !cleared {
		t.Fatal("final skip did not clear source rows and session fingerprint")
	}
	replayed := call(f.p, "POST", path, id, input, 202)
	if replayed.SkippedRows != 3 || !slices.Equal(replayed.Skipped, expected) || replayed.Status != "succeeded" {
		t.Fatalf("lost original job after replay: %+v", replayed)
	}
	jobs = mutationDecode[[]c.CSVImportSummary](t, request(f.p, "GET", listPath, "", nil, 200))
	if !slices.ContainsFunc(jobs, func(job c.CSVImportSummary) bool { return job.ID == id && job.SkippedRows == 3 && job.Skipped == nil }) {
		t.Fatal("job list must include the skipped count only")
	}

	// The deadline can pass while Metadata or the session checker responds.
	id = c.NewID()
	input.Chunks = [][]c.TransactionOperation{{create("expired", "ONE")}}
	call(f.p, "POST", path, id, input, 202)
	process()
	cfg.SessionChecker = csvTestSessionChecker(func(ctx context.Context, check c.SessionCheck) (c.Session, error) {
		// The database enforces expiry. Observe its clock on a separate
		// connection rather than assuming the host and database clocks advance together.
		wait, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for {
			var expired bool
			err := f.engine.DB().QueryRowContext(wait, "SELECT expires_at<=UTC_TIMESTAMP(6) FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?", f.p.TenantID, f.p.Subject, id).Scan(&expired)
			if err != nil {
				return c.Session{}, err
			}
			if expired {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		return checker.CheckSession(ctx, check)
	})
	api = NewHandler(cfg)
	if _, err := f.engine.DB().Exec("UPDATE af_data_csv_imports SET expires_at=UTC_TIMESTAMP(6)+INTERVAL 2 SECOND WHERE tenant_id=? AND subject_id=? AND id=?", f.p.TenantID, f.p.Subject, id); err != nil {
		t.Fatal(err)
	}
	call(f.p, "PUT", path+"/"+id+"/failed-chunk", "", skip(0, "expired"), 409)
	process()
	expired := call(f.p, "GET", path+"/"+id, "", nil, 200)
	if expired.Status != "expired" || expired.Revision != 0 || expired.SkippedRows != 0 || expired.Completed != 0 || f.transactionCounts()[1] != 6 {
		t.Fatalf("expired correction changed task: %+v", expired)
	}

	cfg.SessionChecker = checker
	api = NewHandler(cfg)
	var pausedIDs []string
	for range 4 {
		jobID := c.NewID()
		call(f.p, "POST", path, jobID, input, 202)
		call(f.p, "PUT", path+"/"+jobID+"/pause", "", pause, 200)
		pausedIDs = append(pausedIDs, jobID)
	}
	call(f.p, "POST", path, c.NewID(), input, 429)
	jobPath := path + "/" + pausedIDs[0]
	if _, err := f.engine.DB().Exec("UPDATE af_data_csv_imports SET expires_at=UTC_TIMESTAMP(6) WHERE tenant_id=? AND subject_id=? AND id=?", f.p.TenantID, f.p.Subject, pausedIDs[0]); err != nil {
		t.Fatal(err)
	}
	call(f.p, "PUT", jobPath+"/pause", "", resume, 409)
	process()
	if got := call(f.p, "GET", jobPath, "", nil, 200); got.Status != "expired" || got.Completed != 0 {
		t.Fatalf("paused import did not expire: %+v", got)
	}
	for _, jobID := range pausedIDs[1:] {
		if got := call(f.p, "DELETE", path+"/"+jobID, "", nil, 200); got.Status != "canceled" {
			t.Fatal("paused import did not cancel")
		}
	}
}
