package data

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLManagedCSVLinks(t *testing.T)      { testManagedCSVLinks(t, "mysql") }
func TestPostgreSQLManagedCSVLinks(t *testing.T) { testManagedCSVLinks(t, "postgresql") }

func testManagedCSVLinks(t *testing.T, driver string) {
	if os.Getenv("DATA_TEST_CSV_WORKER") != "1" {
		t.Skip("requires disposable CSV worker databases")
	}
	for _, mode := range []string{"plain", "temporal"} {
		t.Run(mode, func(t *testing.T) {
			f := newManagedTransactionFixture(t, driver, func(l *c.Link) { l.Temporal = mode == "temporal" })
			worker, p := managedReceiptWorker(t, f)
			cfg := worker.cfg
			cookie := digest(c.NewID())
			cfg.SessionChecker = csvTestSessionChecker(func(_ context.Context, r c.SessionCheck) (c.Session, error) {
				if r.Token != cookie && (r.Token != "" || r.SessionFingerprint != sessionFingerprint(cookie)) {
					return c.Session{}, &platform.AccessError{Status: 401}
				}
				return c.Session{User: c.User{ID: p.Subject, TenantID: p.TenantID, Enabled: true}, CSRFToken: digest(cookie), ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
			})
			app := ProtectResources(platform.ProtectSessionRoutes(cfg.ServiceToken, false, cfg.SessionChecker, NewHandler(cfg)))
			job := &managedCSVJob{t: t, cfg: cfg, app: app, tenant: p.TenantID, owner: p.Subject, cookie: cookie, id: c.NewID()}
			db := cfg.Engine.DB()
			var occupied bool
			if err := db.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM af_data_csv_imports)").Scan(&occupied); err != nil || occupied {
				t.Fatal("expected empty isolated queue")
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				for _, name := range []string{"af_data_csv_imports", "af_data_csv_import_owners"} {
					if _, err := db.ExecContext(ctx, worker.platformBind("DELETE FROM "+name+" WHERE tenant_id=?"), p.TenantID); err != nil {
						t.Error("clean up import fixture")
					}
				}
			})
			left, right := c.NewID(), c.NewID()
			f.add(t, f.left, left, "LEFT", "D1", nil)
			f.add(t, f.right, right, "RIGHT", "D1", nil)
			a, b := transactionCreate(f.left.ID, "a", "A"), transactionCreate(f.right.ID, "b", "B")
			a.SchemaETag, b.SchemaETag = digest(f.left), digest(f.right)
			links := [][]c.TransactionLinkCreate{
				{{ClientKey: "first", LinkID: f.edge.ID, Source: c.TransactionEndpoint{ClientKey: "a"}, Target: c.TransactionEndpoint{ID: right}}},
				{{ClientKey: "second", LinkID: f.edge.ID, Source: c.TransactionEndpoint{ID: left}, Target: c.TransactionEndpoint{ClientKey: "b"}}},
			}
			if mode == "temporal" {
				for _, edges := range links {
					edges[0].ValidFrom = "2026-01-01T00:00:00.000001Z"
				}
			}
			job.input = c.CSVImportRequest{SchemaID: f.left.ID, ETag: a.SchemaETag, MultiSource: true, Chunks: [][]c.TransactionOperation{{a}, {b}}, Links: links}
			check := func(wantA, wantB int) {
				t.Helper()
				var raw []byte
				var plan csvTargetPlan
				if err := db.QueryRowContext(t.Context(), worker.platformBind("SELECT mapped_target FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?"), p.TenantID, p.Subject, job.id).Scan(&raw); err != nil || json.Unmarshal(raw, &plan) != nil || len(plan.Chunks) != 2 {
					t.Fatal("missing persisted chunk directory")
				}
				for i, want := range []int{wantA, wantB} {
					chunk := plan.Chunks[i]
					row := job.input.Chunks[i][0]
					if chunk.SchemaID != row.SchemaID || chunk.ETag != row.SchemaETag || len(chunk.Links) != want || want == 1 && chunk.Links[0].ClientKey != links[i][0].ClientKey {
						t.Fatal("changed target identity or retained completed links")
					}
				}
			}
			job.call("POST", "", job.input, 202)
			check(1, 1)
			job.step()
			job.status("queued", 1)
			check(0, 1)
			f.txCounts(t, 2, 1, 1, 1, -1, 1)
			job.step()
			job.status("succeeded", 2)
			check(0, 0)
			job.call("POST", "", job.input, 202)
			job.step()
			f.txCounts(t, 2, 2, 2, 2, -1, 2)
			list := mutationDecode[[]c.CSVImportSummary](t, job.call("GET", "?schemaId="+f.right.ID, nil, 200))
			if len(list) != 1 || list[0].ID != job.id || list[0].Status != "succeeded" {
				t.Fatal("secondary model cannot find completed task")
			}
			job.id = c.NewID()
			job.call("POST", "", job.input, 202)
			job.call("DELETE", "/"+job.id, nil, 200)
			job.status("canceled", 0)
			check(0, 0)
			f.txCounts(t, 2, 2, 2, 2, -1, 2)
		})
	}
}
