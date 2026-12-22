package data

import (
	"bytes"
	"context"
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

func verifyMappedCSVImport(t *testing.T, f *mappedWriteFixture) {
	p := c.Principal{TenantID: f.source.TenantID, Subject: "csv-writer"}
	cfg := f.cfg
	cfg.ImportAndSnapshotTenantID = p.TenantID
	revoked := false
	cfg.SessionChecker = csvTestSessionChecker(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		if revoked || len(check.SessionFingerprint) != 64 {
			return c.Session{}, &platform.AccessError{Status: 401}
		}
		return c.Session{User: c.User{ID: p.Subject, TenantID: p.TenantID, Enabled: true}, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	api := NewHandler(cfg)
	driver := f.source.Driver
	table, _ := sourceQuote(driver, f.current.Definition.Schema.StorageBinding.Table)
	t.Cleanup(func() {
		for _, name := range []string{"af_data_csv_imports", "af_data_csv_import_owners"} {
			_, _ = cfg.Engine.DB().Exec("DELETE FROM "+name+" WHERE tenant_id=?", p.TenantID)
		}
	})
	call := func(method, path, key string, body any, want int) c.CSVImportStatus {
		t.Helper()
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "/data/csv-imports"+path, bytes.NewReader(raw))
		r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: strings.Repeat("a", 64)})
		r.Header.Set("Idempotency-Key", key)
		r = r.WithContext(platform.WithPrincipal(f.ctx, p))
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("CSV %s: %d want %d: %s", method, w.Code, want, w.Body)
		}
		var job c.CSVImportStatus
		if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		return job
	}
	process := func() {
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
	call("POST", "", id, input, 422)
	if err := InitializeMappedWrites(f.ctx, cfg, p.TenantID, schema); err != nil {
		t.Fatal(err)
	}
	t.Run("cancel while receipt source unavailable", func(t *testing.T) {
		jobID := c.NewID()
		call("POST", "", jobID, input, 202)
		isolated := cfg
		isolated.SourceNetworkPolicy = nil
		worker := handler{cfg: isolated, client: cfg.HTTPClient}
		if err := worker.processCSVImport(f.ctx); err == nil {
			t.Fatal("receipt check unexpectedly succeeded")
		}
		if job := call("DELETE", "/"+jobID, "", nil, 200); job.Status != "canceling" || job.Completed != 0 {
			t.Fatalf("unconfirmed cancel: %+v", job)
		}
		var discarded bool
		if err := cfg.Engine.DB().QueryRow("SELECT chunk_data IS NULL AND fingerprint='' AND mapped_pending<>'' FROM af_data_csv_imports WHERE tenant_id=? AND id=?", p.TenantID, jobID).Scan(&discarded); err != nil || !discarded {
			t.Fatal("cancel must discard the input and retain the pending receipt")
		}
		for _, preview := range []bool{true, false} {
			w := f.request("POST", "/internal/definitions/"+schema+"/managed-storage-lifecycle", c.ManagedLinkLifecycle{Digest: etag, Preview: preview}, "")
			if w.Code != 409 || !strings.Contains(w.Body.String(), "definition_csv_import_in_use") {
				t.Fatalf("pending receipt did not block pause: %d %s", w.Code, w.Body)
			}
		}
		process()
		if job := call("GET", "/"+jobID, "", nil, 200); job.Status != "canceled" || job.Completed != 0 {
			t.Fatalf("cancel after reconnect: %+v", job)
		}
	})
	call("POST", "", id, input, 202)
	process()
	process()
	failed := call("GET", "/"+id, "", nil, 200)
	if failed.Completed != 1 || failed.Status != "failed" || failed.Error == nil || failed.Error.Code != "constraint_conflict" {
		t.Fatalf("failed chunk: %+v", failed)
	}
	var rows int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("partial source chunk: %d %v", rows, err)
	}
	call("PUT", "/"+id+"/failed-chunk", "", c.CSVImportCorrection{Revision: 0, SkipClientKeys: []string{"one"}}, 200)
	process()
	done := call("POST", "", id, input, 202)
	if done.Status != "succeeded" || done.Completed != 2 || done.SkippedRows != 1 {
		t.Fatalf("replay after repair: %+v", done)
	}
	t.Run("multi-model terminal cleanup keeps source identity", func(t *testing.T) {
		for _, finish := range []string{"commit", "recovered", "cancel", "expire"} {
			t.Run(finish, func(t *testing.T) {
				jobID := c.NewID()
				input := c.CSVImportRequest{SchemaID: schema, ETag: etag, MultiSource: true,
					Chunks: [][]c.TransactionOperation{{row("cleanup-" + finish)}, {row("cleanup-" + finish + "-next")}}}
				call("POST", "", jobID, input, 202)
				process()
				var targetRaw []byte
				if err := cfg.Engine.DB().QueryRow("SELECT mapped_target FROM af_data_csv_imports WHERE tenant_id=? AND id=?", p.TenantID, jobID).Scan(&targetRaw); err != nil {
					t.Fatal(err)
				}
				var plan csvTargetPlan
				if err := json.Unmarshal(targetRaw, &plan); err != nil || len(plan.Chunks) != 2 {
					t.Fatalf("missing multi-model directory: %v", err)
				}
				// Represent an older completed chunk whose business input was
				// retained; the current mapped chunk still has no Link writes.
				plan.Chunks[0].Links = []c.TransactionLinkCreate{{LinkID: c.NewID(), ClientKey: "old-edge", Source: c.TransactionEndpoint{ID: c.NewID()}, Target: c.TransactionEndpoint{ClientKey: "old-row"}}}
				targetRaw, _ = json.Marshal(plan)
				if _, err := cfg.Engine.DB().Exec("UPDATE af_data_csv_imports SET mapped_target=? WHERE tenant_id=? AND id=?", targetRaw, p.TenantID, jobID); err != nil {
					t.Fatal(err)
				}
				want := "succeeded"
				switch finish {
				case "recovered":
					chunk := input.Chunks[1]
					hash := digest(chunk)
					if _, err := cfg.Engine.DB().Exec("UPDATE af_data_csv_imports SET mapped_pending=? WHERE tenant_id=? AND id=?", hash, p.TenantID, jobID); err != nil {
						t.Fatal(err)
					}
					tx, err := cfg.Engine.DB().BeginTx(f.ctx, nil)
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
					call("DELETE", "/"+jobID, "", nil, 200)
					want = "canceled"
				case "expire":
					if _, err := cfg.Engine.DB().Exec("UPDATE af_data_csv_imports SET expires_at='2000-01-01' WHERE tenant_id=? AND id=?", p.TenantID, jobID); err != nil {
						t.Fatal(err)
					}
					want = "expired"
				}
				process()
				if job := call("GET", "/"+jobID, "", nil, 200); job.Status != want {
					t.Fatalf("terminal state: %+v", job)
				}
				if err := cfg.Engine.DB().QueryRow("SELECT mapped_target FROM af_data_csv_imports WHERE tenant_id=? AND id=?", p.TenantID, jobID).Scan(&targetRaw); err != nil {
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
			call("POST", "", id, input, 202)
			chunk := input.Chunks[0]
			hash := digest(chunk)
			var targetRaw []byte
			if err := cfg.Engine.DB().QueryRow("SELECT mapped_target FROM af_data_csv_imports WHERE tenant_id=? AND id=?", p.TenantID, id).Scan(&targetRaw); err != nil {
				t.Fatal(err)
			}
			var target mappedCSVTarget
			if err := json.Unmarshal(targetRaw, &target); err != nil {
				t.Fatal(err)
			}
			if _, err := cfg.Engine.DB().Exec("UPDATE af_data_csv_imports SET mapped_pending=? WHERE tenant_id=? AND id=?", hash, p.TenantID, id); err != nil {
				t.Fatal(err)
			}
			tx, err := cfg.Engine.DB().BeginTx(f.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			// Commit the real source transaction, then lose the platform
			// checkpoint. The next worker must rely solely on the source receipt.
			step := mappedCSVChunk{target: target, schema: schema, etag: etag, rows: chunk, key: "csv-job:" + id + ":0:0", hash: hash}
			err = f.h.writeMappedCSVChunk(f.ctx, tx, p, step, func() error { return nil }, func() error {
				_, e := tx.Exec("UPDATE af_data_csv_imports SET next_chunk=1,mapped_pending='' WHERE tenant_id=? AND id=?", p.TenantID, id)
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
				if got := call("PUT", "/"+id+"/pause", "", c.CSVImportPause{Paused: true}, 200); got.Status != "pausing" {
					t.Fatal(got.Status)
				}
				want = "paused"
			case "cancel":
				if got := call("DELETE", "/"+id, "", nil, 200); got.Status != "canceling" {
					t.Fatal(got.Status)
				}
				want = "canceled"
			case "expire":
				if _, err := cfg.Engine.DB().Exec("UPDATE af_data_csv_imports SET expires_at=UTC_TIMESTAMP(6) WHERE tenant_id=? AND id=?", p.TenantID, id); err != nil {
					t.Fatal(err)
				}
				want = "expired"
			}
			process()
			got := call("GET", "/"+id, "", nil, 200)
			if got.Completed != 1 || got.Status != want {
				t.Fatalf("uncertain commit: %+v", got)
			}
			if finish == "resume" {
				process()
				got = call("GET", "/"+id, "", nil, 200)
				if got.Status != "failed" || got.Error == nil || got.Error.Code != "import_session_changed" {
					t.Fatal("revocation did not stop the next chunk")
				}
				call("DELETE", "/"+id, "", nil, 200)
			}
			if finish == "pause" {
				process()
				call("PUT", "/"+id+"/pause", "", c.CSVImportPause{ControlRevision: got.ControlRevision}, 403)
				revoked = false
				call("PUT", "/"+id+"/pause", "", c.CSVImportPause{ControlRevision: got.ControlRevision}, 200)
				process()
				if job := call("GET", "/"+id, "", nil, 200); job.Status != "succeeded" || job.Completed != 2 {
					t.Fatalf("resumed mapped import: %+v", job)
				}
			}
			wantRows := 1
			if finish == "pause" {
				wantRows = 2
			}
			if err := f.db.QueryRow(sourceBind(driver, "SELECT COUNT(*) FROM "+table+" WHERE code IN (?,?)"), finish, finish+"-next").Scan(&rows); err != nil || rows != wantRows {
				t.Fatalf("incorrect source rows after %s: %d %v", finish, rows, err)
			}
		})
	}
	t.Run("concurrent workers", func(t *testing.T) {
		id := c.NewID()
		input.Chunks = [][]c.TransactionOperation{{row("parallel-1"), row("parallel-2")}, {row("parallel-3")}}
		call("POST", "", id, input, 202)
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
		if job := call("GET", "/"+id, "", nil, 200); job.Status != "succeeded" || job.Completed != 2 {
			t.Fatalf("concurrent import: %+v", job)
		}
		var receipts, events int
		if err := f.db.QueryRow(sourceControlSQL(driver, "SELECT COUNT(*) FROM af_source_write_receipts WHERE tenant_id=? AND operation=? AND request_key LIKE ?"), p.TenantID, csvReceiptOperation, "csv-job:"+id+":%").Scan(&receipts); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRow(sourceControlSQL(driver, "SELECT COUNT(*) FROM af_source_write_outbox o JOIN "+table+" r ON r.id=o.entity_id WHERE o.tenant_id=? AND o.schema_id=? AND r.code LIKE 'parallel-%'"), p.TenantID, schema).Scan(&events); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRow("SELECT COUNT(*) FROM " + table + " WHERE code LIKE 'parallel-%'").Scan(&rows); err != nil || receipts != 2 || events != 3 || rows != 3 {
			t.Fatalf("unexpected concurrent effects: %d receipts, %d events, %d rows: %v", receipts, events, rows, err)
		}
	})
	t.Run("timed out chunk releases worker", func(t *testing.T) {
		slow, other := c.NewID(), c.NewID()
		input.Chunks = [][]c.TransactionOperation{{row("slow")}}
		call("POST", "", slow, input, 202)
		input.Chunks = [][]c.TransactionOperation{{row("other")}}
		call("POST", "", other, input, 202)
		if _, err := cfg.Engine.DB().Exec("UPDATE af_data_csv_imports SET retry_at=UTC_TIMESTAMP(6)-INTERVAL 1 MINUTE WHERE tenant_id=? AND id=?", p.TenantID, slow); err != nil {
			t.Fatal(err)
		}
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
		if err := cfg.Engine.DB().QueryRow(`SELECT status='queued' AND next_chunk=0 AND mapped_pending<>'' AND retry_at>UTC_TIMESTAMP(6)
 FROM af_data_csv_imports WHERE tenant_id=? AND id=?`, p.TenantID, slow).Scan(&deferred); err != nil || !deferred {
			t.Fatal("timed-out work must retain its intent and yield to the next job")
		}
		process()
		if got := call("GET", "/"+other, "", nil, 200); got.Status != "succeeded" {
			t.Fatalf("second job did not advance: %+v", got)
		}
		if _, err := cfg.Engine.DB().Exec("UPDATE af_data_csv_imports SET retry_at=UTC_TIMESTAMP(6) WHERE tenant_id=? AND id=?", p.TenantID, slow); err != nil {
			t.Fatal(err)
		}
		process()
		if got := call("GET", "/"+slow, "", nil, 200); got.Status != "succeeded" {
			t.Fatalf("retry did not succeed: %+v", got)
		}
		if err := f.db.QueryRow("SELECT COUNT(*) FROM " + table + " WHERE code IN ('slow','other')").Scan(&rows); err != nil || rows != 2 {
			t.Fatalf("incorrect timeout recovery rows: %d %v", rows, err)
		}
	})
}
