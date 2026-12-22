package data

import (
	"context"
	"os"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLManagedCSVTextRepair(t *testing.T) {
	if os.Getenv("DATA_TEST_CSV_WORKER") != "1" {
		t.Skip("requires DATA_TEST_CSV_WORKER=1 and a dedicated disposable database")
	}
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_WRITE_TEST_DSN")
	var occupied bool
	if err := engine.DB().QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM af_data_csv_imports)").Scan(&occupied); err != nil || occupied {
		t.Fatal("refusing to run the global CSV worker without an empty queue")
	}

	for _, name := range []string{"Insert", "NewRowFilter"} {
		t.Run(name, func(t *testing.T) {
			f := newManagedCSVJob(t, engine)
			if name == "NewRowFilter" {
				base := f.cfg.Authorizer
				var checked bool
				f.cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
					decision, err := base.Authorize(ctx, p, req)
					if req.Operation == "instance.create" {
						checked = true
						decision.NewRowFilter = &c.Expression{Op: "ne", Field: testFieldCode, Value: raw("denied")}
					}
					return decision, err
				})
				t.Cleanup(func() {
					if !checked {
						t.Error("missing create authorization with row filter")
					}
				})
			}
			testManagedCSVTextRepair(t, f)
		})
	}
}

func testManagedCSVTextRepair(t *testing.T, f *managedCSVJob) {
	// Use a non-indexed text field after a valid row in the same chunk.
	const key = "row-17"
	firstChunk := func(dept string) []c.TransactionOperation {
		rows := f.chunk("A", "B")
		rows[1].ClientKey = key
		rows[1].Values[testFieldDept] = raw(dept)
		return rows
	}
	f.submit(firstChunk("研发\x00部"), f.chunk("C"))
	f.step()
	failed := f.status("failed", 0)
	if e := failed.Error; e.Code != "invalid_value" || e.ClientKey != key || e.FieldID != testFieldDept {
		t.Fatalf("unexpected CSV text error: code=%q clientKey=%q fieldId=%q", e.Code, e.ClientKey, e.FieldID)
	}
	f.effects(1) // Only the failed transaction receipt survives rollback.

	path := "/" + f.id + "/failed-chunk"
	repair := mutationDecode[c.CSVImportRepair](t, f.call("GET", path, nil, 200))
	if repair.Revision != failed.Revision || !slices.Equal(repair.ClientKeys, []string{"1", key}) {
		t.Fatal("failed chunk lost its revision or original row keys")
	}
	const corrected = "研发二部"
	f.call("PUT", path, c.CSVImportCorrection{Revision: repair.Revision, Chunk: firstChunk(corrected)}, 200)
	if queued := f.status("queued", 0); queued.Revision != failed.Revision+1 {
		t.Fatal("text correction did not advance the input revision")
	}
	f.step()
	f.status("queued", 1)
	f.effects(2, "A", "B")
	query := "SELECT " + quote(columnName(testFieldDept)) + " FROM " + quote(tableName(f.input.SchemaID)) +
		" WHERE tenant_id=? AND " + quote(columnName(testFieldCode)) + "=?"
	var dept string
	if err := f.cfg.Engine.DB().QueryRowContext(t.Context(), managedSQL(query, true), f.tenant, "B").Scan(&dept); err != nil {
		t.Fatalf("read corrected CSV row: %T", err)
	}
	if dept != corrected {
		t.Fatal("failed row did not retain the corrected text")
	}
	f.step()
	f.status("succeeded", 2)
	f.effects(3, "A", "B", "C")
}
