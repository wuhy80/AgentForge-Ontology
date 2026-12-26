package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLMappedCSVImport(t *testing.T) {
	for _, isolation := range []string{"dedicated", "column"} {
		t.Run(isolation, func(t *testing.T) { verifyMappedCSVImport(t, mappedWriteFixtureFor(t, isolation, "")) })
	}
}

func TestPostgresMappedCSVImport(t *testing.T) {
	for _, isolation := range []string{"dedicated", "column"} {
		t.Run(isolation, func(t *testing.T) { verifyMappedCSVImport(t, mappedWriteSourceFixture(t, "postgresql", isolation, "")) })
	}
}

func TestPostgreSQLPlatformMappedCSVImport(t *testing.T) {
	// Run serially because each dedicated source has a single owner.
	for _, driver := range []string{"mysql", "postgresql"} {
		for _, isolation := range []string{"dedicated", "column"} {
			t.Run(driver+"/"+isolation, func(t *testing.T) {
				f := newMappedWritePlatformFixture(t, "postgresql", driver, isolation, "", func(d *c.Definition) {
					if driver == "mysql" && isolation == "column" {
						forwardFulltextDefinition(d)
					}
				})
				f.publishMappedWriteHTTP()
				t.Run("reject unsupported mapped targets", func(t *testing.T) {
					split := cloneMigrationDefinition(f.current.Definition)
					m := split.Schema.Properties[2].Mapping
					m.Table, m.KeyColumn, m.TenantColumn = "extra_table", "id", split.Schema.StorageBinding.TenantColumn
					reject := func(d c.Definition, code string) {
						t.Helper()
						_, err := f.h.mappedCSVTarget(f.ctx, c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"})
						assertImportProblem(t, err, code)
					}
					reject(split, "mapped_writes_unsupported")
					// A declaration without its physical index is never enough.
					fulltext := cloneMigrationDefinition(f.current.Definition)
					fulltext.Schema.Indexes = append(fulltext.Schema.Indexes, c.Index{ID: c.NewID(), Name: "业务键全文", Type: "fulltext", FieldIDs: []string{f.code}})
					if driver == "mysql" {
						reject(fulltext, "search_index_changed")
					} else {
						reject(fulltext, "search_storage_unsupported")
					}
				})
				verifyMappedCSVImport(t, f)
			})
		}
	}
}

func verifyMappedCSVImport(t *testing.T, f *mappedWriteFixture) {
	p := c.Principal{TenantID: f.source.TenantID, Subject: "csv-writer"}
	cfg := f.cfg
	cfg.ImportAndSnapshotTenantID = p.TenantID
	cookie := strings.Repeat("a", 64)
	revoked := false
	cfg.SessionChecker = csvTestSessionChecker(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		if revoked || check.Method != http.MethodGet || check.Token != "" || check.SessionFingerprint != sessionFingerprint(cookie) {
			return c.Session{}, &platform.AccessError{Status: 401}
		}
		return c.Session{User: c.User{ID: p.Subject, TenantID: p.TenantID, Enabled: true}, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	api := NewHandler(cfg)
	driver := f.source.Driver
	table, err := sourceQuote(driver, f.current.Definition.Schema.StorageBinding.Table)
	if err != nil {
		t.Fatal(err)
	}
	// Job state belongs to the platform, even when the source uses a different dialect.
	db, bind, now := cfg.Engine.DB(), f.h.platformBind, f.h.platformNow()
	const matchJob = " WHERE tenant_id=? AND subject_id=? AND id=?"
	jobRow := func(id, columns string) *sql.Row {
		return db.QueryRowContext(f.ctx, bind("SELECT "+columns+" FROM af_data_csv_imports"+matchJob), p.TenantID, p.Subject, id)
	}
	updateJob := func(t *testing.T, id, set string, args ...any) {
		t.Helper()
		result, err := db.ExecContext(f.ctx, bind("UPDATE af_data_csv_imports SET "+set+matchJob), append(args, p.TenantID, p.Subject, id)...)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatal("expected to update exactly one mapped CSV job")
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, name := range []string{"af_data_csv_imports", "af_data_csv_import_owners"} {
			if _, err := db.ExecContext(ctx, bind("DELETE FROM "+name+" WHERE tenant_id=?"), p.TenantID); err != nil {
				t.Errorf("could not clean up mapped CSV fixture in %s: %v", name, err)
			}
		}
	})
	request := func(t *testing.T, method, path, key string, body any, want int) *httptest.ResponseRecorder {
		t.Helper()
		raw := mustMutationJSON(t, body)
		r := httptest.NewRequest(method, "/data/csv-imports"+path, bytes.NewReader(raw))
		r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: cookie})
		r.Header.Set("Idempotency-Key", key)
		r = r.WithContext(platform.WithPrincipal(f.ctx, p))
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("CSV %s %s: HTTP %d (%s), want %d", method, path, w.Code, mutationDecode[c.Error](t, w).Code, want)
		}
		return w
	}
	call := func(t *testing.T, method, path, key string, body any, want int) c.CSVImportStatus {
		t.Helper()
		return mutationDecode[c.CSVImportStatus](t, request(t, method, path, key, body, want))
	}
	reject := func(t *testing.T, method, path, key string, body any, status int, code string) {
		t.Helper()
		got := mutationDecode[c.Error](t, request(t, method, path, key, body, status))
		if got.Code != code {
			t.Fatalf("CSV %s %s: error %q, want %q", method, path, got.Code, code)
		}
	}
	process := func(t *testing.T) {
		t.Helper()
		worker := handler{cfg: cfg, client: cfg.HTTPClient}
		if err := worker.processCSVImport(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	schema, etag := f.current.Definition.ID, f.current.ETag
	row := func(code string) c.TransactionOperation {
		return c.TransactionOperation{ClientKey: code, SchemaID: schema, SchemaETag: etag, Operation: "create", Values: f.values(code, "9007199254740993.1000")}
	}
	input := c.CSVImportRequest{SchemaID: schema, ETag: etag, Chunks: [][]c.TransactionOperation{{row("one")}, {row("two"), row("one")}}}
	id := c.NewID()
	reject(t, "POST", "", id, input, 422, "mapped_write_not_initialized")
	if err := InitializeMappedWrites(f.ctx, cfg, p.TenantID, schema); err != nil {
		t.Fatal(err)
	}
	links := []c.TransactionLinkCreate{{
		LinkID: c.NewID(), ClientKey: "edge", Source: c.TransactionEndpoint{ClientKey: "one"}, Target: c.TransactionEndpoint{ID: c.NewID()},
	}}
	linked := input
	linked.Links = [][]c.TransactionLinkCreate{links, nil}
	reject(t, "POST", "", id, linked, 422, "import_links_unsupported")
	t.Run("reject stored links on a mapped chunk", func(t *testing.T) {
		jobID := c.NewID()
		submission := input
		submission.MultiSource = true
		call(t, "POST", "", jobID, submission, 202)
		var targetRaw []byte
		if err := jobRow(jobID, "mapped_target").Scan(&targetRaw); err != nil {
			t.Fatal(err)
		}
		targetRaw, err := csvSetChunkLinks(targetRaw, 0, submission.Chunks, schema, etag, links)
		if err != nil {
			t.Fatal(err)
		}
		updateJob(t, jobID, "mapped_target=?", string(targetRaw))
		process(t)
		job := call(t, "GET", "/"+jobID, "", nil, 200)
		if job.Status != "failed" || job.Completed != 0 || job.Error == nil || job.Error.Code != "import_links_unsupported" {
			t.Fatal("worker must reject a mapped chunk with stored Link input")
		}
		call(t, "DELETE", "/"+jobID, "", nil, 200)
	})
	t.Run("worker enforces current row policy", func(t *testing.T) {
		jobID := c.NewID()
		submission := c.CSVImportRequest{SchemaID: schema, ETag: etag, Chunks: [][]c.TransactionOperation{{row("allowed"), row("denied")}}}
		call(t, "POST", "", jobID, submission, 202)
		restricted := cfg
		restricted.Authorizer = authorizerFunc(func(_ context.Context, principal c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			return c.Decision{
				Allow:      principal.TenantID == p.TenantID && principal.Subject == p.Subject && req.Operation == "instance.create" && req.ResourceID == schema,
				ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: "csv-row-policy",
				NewRowFilter: &c.Expression{Op: "eq", Field: f.code, Value: raw("allowed")},
			}, nil
		})
		if err := newDataHandler(restricted).processCSVImport(f.ctx); err != nil {
			t.Fatal(err)
		}
		job := call(t, "GET", "/"+jobID, "", nil, 200)
		if job.Status != "failed" || job.Completed != 0 || job.Error == nil || job.Error.Code != "forbidden_row" {
			t.Fatal("worker did not enforce the current create policy on every row")
		}
		call(t, "DELETE", "/"+jobID, "", nil, 200)
	})
	t.Run("cancel while receipt source unavailable", func(t *testing.T) {
		jobID := c.NewID()
		call(t, "POST", "", jobID, input, 202)
		isolated := cfg
		isolated.SourceNetworkPolicy = nil
		worker := handler{cfg: isolated, client: cfg.HTTPClient}
		if err := worker.processCSVImport(f.ctx); err == nil {
			t.Fatal("receipt check unexpectedly succeeded")
		}
		if job := call(t, "DELETE", "/"+jobID, "", nil, 200); job.Status != "canceling" || job.Completed != 0 {
			t.Fatalf("unconfirmed cancel: %+v", job)
		}
		var discarded bool
		var pending string
		if err := jobRow(jobID, "chunk_data IS NULL AND fingerprint='',mapped_pending").Scan(&discarded, &pending); err != nil || !discarded || pending != digest(input.Chunks[0]) {
			t.Fatal("cancel must discard the input and retain the pending receipt")
		}
		for _, preview := range []bool{true, false} {
			w := f.request("POST", "/internal/definitions/"+schema+"/managed-storage-lifecycle", c.ManagedLinkLifecycle{Digest: etag, Preview: preview}, "")
			if w.Code != 409 || mutationDecode[c.Error](t, w).Code != "definition_csv_import_in_use" {
				t.Fatalf("pending receipt did not block pause: %d", w.Code)
			}
		}
		process(t)
		if job := call(t, "GET", "/"+jobID, "", nil, 200); job.Status != "canceled" || job.Completed != 0 {
			t.Fatalf("cancel after reconnect: %+v", job)
		}
	})
	var rows int
	if err := f.db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM "+table).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rejected or canceled chunk left source rows: %d %v", rows, err)
	}
	call(t, "POST", "", id, input, 202)
	process(t)
	process(t)
	failed := call(t, "GET", "/"+id, "", nil, 200)
	if failed.Completed != 1 || failed.Status != "failed" || failed.Error == nil || failed.Error.Code != "constraint_conflict" {
		t.Fatalf("failed chunk: %+v", failed)
	}
	if err := f.db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM "+table).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("partial source chunk: %d %v", rows, err)
	}
	reject(t, "PUT", "/"+id+"/failed-chunk", "", c.CSVImportCorrection{Revision: 0, Chunk: input.Chunks[1], Links: &links}, 422, "import_links_unsupported")
	repair := c.CSVImportCorrection{Revision: 0, SkipClientKeys: []string{"one"}}
	revoked = true
	reject(t, "PUT", "/"+id+"/failed-chunk", "", repair, 403, "import_session_changed")
	revoked = false
	// The same business key in a different partition must neither conflict
	// with the repaired import nor be overwritten by it.
	otherTenant := c.NewID()
	if f.source.TenantIsolation == "column" {
		stmt := "INSERT INTO " + table + " (tenant_id,id,code,amount) VALUES (?,?,'two',7)"
		if _, err := f.db.ExecContext(f.ctx, sourceBind(driver, stmt), otherTenant, c.NewID()); err != nil {
			t.Fatal(err)
		}
	}
	call(t, "PUT", "/"+id+"/failed-chunk", "", repair, 200)
	process(t)
	done := call(t, "POST", "", id, input, 202)
	if done.Status != "succeeded" || done.Completed != 2 || done.SkippedRows != 1 {
		t.Fatalf("replay after repair: %+v", done)
	}
	if f.source.TenantIsolation == "column" {
		stmt := "SELECT COUNT(*) FROM " + table + " WHERE code='two' AND ((tenant_id=? AND amount=9007199254740993.1000) OR (tenant_id=? AND amount=7))"
		if err := f.db.QueryRowContext(f.ctx, sourceBind(driver, stmt), p.TenantID, otherTenant).Scan(&rows); err != nil || rows != 2 {
			t.Fatal("mapped CSV repair did not preserve both tenant partitions and decimal values")
		}
	}
	t.Run("multi-model terminal cleanup keeps source identity", func(t *testing.T) {
		for _, finish := range []string{"commit", "recovered", "cancel", "expire"} {
			t.Run(finish, func(t *testing.T) {
				jobID := c.NewID()
				input := c.CSVImportRequest{SchemaID: schema, ETag: etag, MultiSource: true,
					Chunks: [][]c.TransactionOperation{{row("cleanup-" + finish)}, {row("cleanup-" + finish + "-next")}}}
				call(t, "POST", "", jobID, input, 202)
				process(t)
				var targetRaw []byte
				if err := jobRow(jobID, "mapped_target").Scan(&targetRaw); err != nil {
					t.Fatal(err)
				}
				var plan csvTargetPlan
				if err := json.Unmarshal(targetRaw, &plan); err != nil || len(plan.Chunks) != 2 {
					t.Fatalf("missing multi-model directory: %v", err)
				}
				for _, target := range plan.Chunks {
					if target.SchemaID != schema || target.ETag != etag || target.Mapped == nil || target.Mapped.SourceID != f.source.ID || len(target.Mapped.Identity) != 64 {
						t.Fatal("mapped CSV directory lost its original source binding")
					}
				}
				// Represent an older completed chunk whose business input was
				// retained; the current mapped chunk still has no Link writes.
				plan.Chunks[0].Links = []c.TransactionLinkCreate{{LinkID: c.NewID(), ClientKey: "old-edge", Source: c.TransactionEndpoint{ID: c.NewID()}, Target: c.TransactionEndpoint{ClientKey: "old-row"}}}
				updateJob(t, jobID, "mapped_target=?", string(mustMutationJSON(t, plan)))
				want := "succeeded"
				switch finish {
				case "recovered":
					chunk := input.Chunks[1]
					hash := digest(chunk)
					updateJob(t, jobID, "mapped_pending=?", hash)
					tx, err := db.BeginTx(f.ctx, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback()
					step := mappedCSVChunk{target: *plan.Chunks[1].Mapped, schema: schema, etag: etag, rows: chunk, key: "csv-job:" + jobID + ":1:0", hash: hash}
					if err := f.h.writeMappedCSVChunk(f.ctx, tx, p, step, func() error { return nil }, func() error { return nil }); err != nil {
						t.Fatal(err)
					}
					if err := tx.Rollback(); err != nil {
						t.Fatal(err)
					}
				case "cancel":
					call(t, "DELETE", "/"+jobID, "", nil, 200)
					want = "canceled"
				case "expire":
					updateJob(t, jobID, "expires_at="+now)
					want = "expired"
				}
				process(t)
				if job := call(t, "GET", "/"+jobID, "", nil, 200); job.Status != want {
					t.Fatalf("terminal state: %+v", job)
				}
				if err := jobRow(jobID, "mapped_target").Scan(&targetRaw); err != nil {
					t.Fatal(err)
				}
				var after csvTargetPlan
				if err := json.Unmarshal(targetRaw, &after); err != nil || len(after.Chunks) != len(plan.Chunks) {
					t.Fatalf("terminal cleanup removed source directory: %v", err)
				}
				for i, target := range after.Chunks {
					before := plan.Chunks[i]
					if len(target.Links) != 0 || target.SchemaID != before.SchemaID || target.ETag != before.ETag || target.Mapped == nil || *target.Mapped != *before.Mapped {
						t.Fatal("terminal cleanup retained Link input or changed source receipt identity")
					}
				}
			})
		}
	})
	for _, finish := range []string{"resume", "cancel", "expire", "pause"} {
		t.Run(finish, func(t *testing.T) {
			id := c.NewID()
			input.Chunks = [][]c.TransactionOperation{{row(finish)}, {row(finish + "-next")}}
			call(t, "POST", "", id, input, 202)
			chunk := input.Chunks[0]
			hash := digest(chunk)
			var targetRaw []byte
			if err := jobRow(id, "mapped_target").Scan(&targetRaw); err != nil {
				t.Fatal(err)
			}
			var target mappedCSVTarget
			if err := json.Unmarshal(targetRaw, &target); err != nil {
				t.Fatal(err)
			}
			updateJob(t, id, "mapped_pending=?", hash)
			tx, err := db.BeginTx(f.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			// Commit the real source transaction, then lose the platform
			// checkpoint. The next worker must rely solely on the source receipt.
			step := mappedCSVChunk{target: target, schema: schema, etag: etag, rows: chunk, key: "csv-job:" + id + ":0:0", hash: hash}
			err = f.h.writeMappedCSVChunk(f.ctx, tx, p, step, func() error { return nil }, func() error {
				_, e := tx.ExecContext(f.ctx, bind("UPDATE af_data_csv_imports SET next_chunk=1,mapped_pending=''"+matchJob), p.TenantID, p.Subject, id)
				return e
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			revoked = true
			defer func() { revoked = false }()
			want := "queued"
			switch finish {
			case "pause":
				if got := call(t, "PUT", "/"+id+"/pause", "", c.CSVImportPause{Paused: true}, 200); got.Status != "pausing" {
					t.Fatal(got.Status)
				}
				want = "paused"
			case "cancel":
				if got := call(t, "DELETE", "/"+id, "", nil, 200); got.Status != "canceling" {
					t.Fatal(got.Status)
				}
				want = "canceled"
			case "expire":
				updateJob(t, id, "expires_at="+now)
				want = "expired"
			}
			process(t)
			got := call(t, "GET", "/"+id, "", nil, 200)
			if got.Completed != 1 || got.Status != want {
				t.Fatalf("uncertain commit: %+v", got)
			}
			if finish == "resume" {
				process(t)
				got = call(t, "GET", "/"+id, "", nil, 200)
				if got.Status != "failed" || got.Error == nil || got.Error.Code != "import_session_changed" {
					t.Fatal("revocation did not stop the next chunk")
				}
				call(t, "DELETE", "/"+id, "", nil, 200)
			}
			if finish == "pause" {
				process(t)
				reject(t, "PUT", "/"+id+"/pause", "", c.CSVImportPause{ControlRevision: got.ControlRevision}, 403, "import_session_changed")
				revoked = false
				call(t, "PUT", "/"+id+"/pause", "", c.CSVImportPause{ControlRevision: got.ControlRevision}, 200)
				process(t)
				if job := call(t, "GET", "/"+id, "", nil, 200); job.Status != "succeeded" || job.Completed != 2 {
					t.Fatalf("resumed mapped import: %+v", job)
				}
			}
			wantRows := 1
			if finish == "pause" {
				wantRows = 2
			}
			if err := f.db.QueryRowContext(f.ctx, sourceBind(driver, "SELECT COUNT(*) FROM "+table+" WHERE code IN (?,?)"), finish, finish+"-next").Scan(&rows); err != nil || rows != wantRows {
				t.Fatalf("incorrect source rows after %s: %d %v", finish, rows, err)
			}
		})
	}
	t.Run("concurrent workers", func(t *testing.T) {
		id := c.NewID()
		input.Chunks = [][]c.TransactionOperation{{row("parallel-1"), row("parallel-2")}, {row("parallel-3")}}
		call(t, "POST", "", id, input, 202)
		worker := handler{cfg: cfg, client: cfg.HTTPClient}
		for range input.Chunks {
			results := make(chan error, 3)
			for range cap(results) {
				go func() { results <- worker.processCSVImport(f.ctx) }()
			}
			for range cap(results) {
				if err := <-results; err != nil {
					t.Fatal(err)
				}
			}
		}
		if job := call(t, "GET", "/"+id, "", nil, 200); job.Status != "succeeded" || job.Completed != 2 {
			t.Fatalf("concurrent import: %+v", job)
		}
		var receipts, events int
		if err := f.db.QueryRowContext(f.ctx, sourceControlSQL(driver, "SELECT COUNT(*) FROM af_source_write_receipts WHERE tenant_id=? AND operation=? AND request_key LIKE ?"), p.TenantID, csvReceiptOperation, "csv-job:"+id+":%").Scan(&receipts); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRowContext(f.ctx, sourceControlSQL(driver, "SELECT COUNT(*) FROM af_source_write_outbox o JOIN "+table+" r ON r.id=o.entity_id WHERE o.tenant_id=? AND o.schema_id=? AND r.code LIKE 'parallel-%'"), p.TenantID, schema).Scan(&events); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM "+table+" WHERE code LIKE 'parallel-%'").Scan(&rows); err != nil || receipts != 2 || events != 3 || rows != 3 {
			t.Fatalf("unexpected concurrent effects: %d receipts, %d events, %d rows: %v", receipts, events, rows, err)
		}
	})
	t.Run("timed out chunk releases worker", func(t *testing.T) {
		slow, other := c.NewID(), c.NewID()
		input.Chunks = [][]c.TransactionOperation{{row("slow")}}
		call(t, "POST", "", slow, input, 202)
		input.Chunks = [][]c.TransactionOperation{{row("other")}}
		call(t, "POST", "", other, input, 202)
		updateJob(t, slow, "retry_at=?", time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
		delayed := cfg
		checks := 0
		delayed.SessionChecker = csvTestSessionChecker(func(ctx context.Context, check c.SessionCheck) (c.Session, error) {
			checks++
			if checks == 2 {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > dataRequestTimeout {
					t.Fatal("mapped chunk has no bounded write deadline")
				}
				<-ctx.Done() // fail the final guard after the INSERT
				return c.Session{}, ctx.Err()
			}
			return cfg.SessionChecker.CheckSession(ctx, check)
		})
		worker := handler{cfg: delayed, client: cfg.HTTPClient}
		if err := worker.processCSVImport(f.ctx); err == nil || checks != 2 {
			t.Fatal("worker did not time out at the final guard")
		}
		var deferred bool
		if err := jobRow(slow, "status='queued' AND next_chunk=0 AND mapped_pending<>'' AND retry_at>"+now).Scan(&deferred); err != nil || !deferred {
			t.Fatal("timed-out work must retain its intent and yield to the next job")
		}
		process(t)
		if got := call(t, "GET", "/"+other, "", nil, 200); got.Status != "succeeded" {
			t.Fatalf("second job did not advance: %+v", got)
		}
		updateJob(t, slow, "retry_at="+now)
		process(t)
		if got := call(t, "GET", "/"+slow, "", nil, 200); got.Status != "succeeded" {
			t.Fatalf("retry did not succeed: %+v", got)
		}
		if err := f.db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM "+table+" WHERE code IN ('slow','other')").Scan(&rows); err != nil || rows != 2 {
			t.Fatalf("incorrect timeout recovery rows: %d %v", rows, err)
		}
	})
	const retained = `SELECT COUNT(*) FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=?
		AND (status NOT IN ('canceled','expired','succeeded') OR chunk_data IS NOT NULL
			OR error_json IS NOT NULL OR fingerprint<>'' OR mapped_pending<>'')`
	if err := db.QueryRowContext(f.ctx, bind(retained), p.TenantID, p.Subject).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("mapped CSV jobs with unfinished state or retained input: %d %v", rows, err)
	}
	// Only the source owns the mapped rows, write receipts and events.
	for _, name := range []string{"af_data_write_receipts", "af_data_transaction_receipts", "af_data_outbox", "af_data_record_history"} {
		if err := db.QueryRowContext(f.ctx, bind("SELECT COUNT(*) FROM "+name+" WHERE tenant_id=?"), p.TenantID).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("unexpected platform effects in %s: %d %v", name, rows, err)
		}
	}
}
