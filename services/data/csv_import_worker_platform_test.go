package data

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedCSVWorker(t *testing.T)      { testManagedCSVWorker(t, "mysql") }
func TestPostgreSQLManagedCSVWorker(t *testing.T) { testManagedCSVWorker(t, "postgresql") }

func testManagedCSVWorker(t *testing.T, driver string) {
	if os.Getenv("DATA_TEST_CSV_WORKER") != "1" {
		t.Skip("requires disposable CSV worker databases")
	}
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	t.Run("ConcurrentQuota", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		h := newDataHandler(f.cfg)
		p := c.Principal{TenantID: f.tenant, Subject: f.owner}
		f.input.Chunks = [][]c.TransactionOperation{f.chunk("A")}
		raw := mustMutationJSON(t, f.input)
		const n = 8
		var failures [n]error
		var wg sync.WaitGroup
		start := make(chan struct{})
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		for i := range failures {
			wg.Go(func() {
				req := httptest.NewRequestWithContext(ctx, "POST", "/data/csv-imports", bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", c.NewID())
				<-start
				_, failures[i] = h.createCSVImport(httptest.NewRecorder(), req, p, sessionFingerprint(f.original))
			})
		}
		close(start)
		wg.Wait()
		accepted := 0
		for _, err := range failures {
			if err == nil {
				accepted++
				continue
			}
			var failure *apiError
			if !errors.As(err, &failure) || failure.status != 429 || failure.code != "csv_import_limit" {
				t.Fatalf("unexpected admission error: %T", err)
			}
		}
		jobs := mutationDecode[[]c.CSVImportSummary](t, f.call("GET", "?schemaId="+f.input.SchemaID, nil, 200))
		if accepted != 4 || len(jobs) != 4 {
			t.Fatal("concurrent submissions exceeded or lost quota")
		}
		f.call("DELETE", "/"+jobs[0].ID, nil, 200)
		f.submit(f.chunk("B"))
	})
	t.Run("CorruptChunk", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.submit(f.chunk("A"))
		stmt := sourceBind(driver, "UPDATE af_data_csv_imports SET chunk_data=?,retry_at=? WHERE tenant_id=? AND subject_id=? AND id=?")
		if _, err := engine.DB().ExecContext(t.Context(), stmt, []byte("["), time.Now().UTC().Add(-time.Hour), f.tenant, f.owner, f.id); err != nil {
			t.Fatal("damage synthetic import chunk")
		}
		first := f.id
		f.id = c.NewID()
		f.submit(f.chunk("B"))
		second := f.id
		f.step()
		f.id = first
		bad := f.status("failed", 0)
		if bad.Error.Code != "invalid_csv_import" || bad.Error.ClientKey != "" {
			t.Fatal("corrupt data must not become an editable row")
		}
		f.effects(0)
		f.step()
		f.id = second
		f.status("succeeded", 1)
		f.effects(1, "B")
		f.call("DELETE", "/"+first, nil, 200)
	})
	t.Run("Restart", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		var occupied bool
		if err := engine.DB().QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM af_data_csv_imports)").Scan(&occupied); err != nil || occupied {
			t.Fatal("expected empty disposable queue")
		}
		f.submit(f.chunk("A"), f.chunk("B"))
		for _, completed := range []int{1, 2} {
			func() {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				done := make(chan struct{})
				go func() { defer close(done); RunCSVImportWorker(ctx, f.cfg) }()
				defer func() {
					cancel()
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Error("worker did not stop after cancellation")
					}
				}()
				ticker := time.NewTicker(80 * time.Millisecond)
				defer ticker.Stop()
				stmt := sourceBind(driver, "SELECT next_chunk FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?")
				for {
					select {
					case <-ctx.Done():
						t.Fatal("timed out waiting for durable progress")
					case <-ticker.C:
						var got int
						if err := engine.DB().QueryRowContext(ctx, stmt, f.tenant, f.owner, f.id).Scan(&got); err != nil {
							t.Fatalf("read progress: %T", err)
						}
						if got == completed {
							return
						}
					}
				}
			}()
			if completed == 1 {
				f.status("queued", 1)
				f.effects(1, "A")
			} else {
				f.status("succeeded", 2)
				f.effects(2, "A", "B")
			}
		}
	})
}
