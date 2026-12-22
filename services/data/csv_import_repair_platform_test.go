package data

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestCSVRepairBudget(t *testing.T) {
	link := c.TransactionLinkCreate{
		LinkID: c.NewID(), ClientKey: "edge<&>", Source: c.TransactionEndpoint{ClientKey: "row"}, Target: c.TransactionEndpoint{ID: c.NewID()},
	}
	temporal := link
	temporal.ValidFrom, temporal.ValidTo = "2026-01-01T00:00:00.000001Z", "2026-02-01T00:00:00Z"
	plan := func(edge c.TransactionLinkCreate) csvTargetPlan {
		return csvTargetPlan{Chunks: []csvChunkTarget{
			{SchemaID: c.NewID(), ETag: digest(c.NewID())},
			{SchemaID: c.NewID(), ETag: digest(c.NewID()), Links: []c.TransactionLinkCreate{edge}},
		}}
	}
	for _, tc := range []struct {
		name   string
		target any
	}{
		{"Plain", nil},
		{"LegacyMapped", mappedCSVTarget{SourceID: c.NewID(), Identity: digest(c.NewID())}},
		{"Linked", plan(link)},
		{"Temporal", plan(temporal)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stored bytes.Buffer
			var planBytes int
			if tc.target != nil {
				planBytes = len(mustMutationJSON(t, tc.target))
				enc := json.NewEncoder(&stored)
				enc.SetEscapeHTML(false)
				enc.SetIndent("", "  ")
				if err := enc.Encode(tc.target); err != nil {
					t.Fatal(err)
				}
			}
			limit := c.MaxDataRequestBytes - 1024 - planBytes
			if err := checkCSVRepairBudget(limit, stored.Bytes()); err != nil {
				t.Fatalf("equal-sized repair rejected: %v", err)
			}
			err := checkCSVRepairBudget(limit+1, stored.Bytes())
			if api, ok := err.(*apiError); !ok || api.status != http.StatusRequestEntityTooLarge || api.code != "request_too_large" {
				t.Fatalf("expected 413 request_too_large one byte over budget, got %v", err)
			}
		})
	}
}

func TestCSVRepairEqualSizePayload(t *testing.T) {
	f := &managedCSVJob{input: c.CSVImportRequest{SchemaID: c.NewID(), ETag: digest(c.NewID()), MultiSource: true}}
	chunks, plan := csvRepairLimitChunks(t, f)
	f.input.Chunks = chunks
	var saved c.CSVImportRequest
	wire := mustMutationJSON(t, f.input)
	if len(wire) > c.MaxDataRequestBytes || json.Unmarshal(wire, &saved) != nil {
		t.Fatal("initial CSV payload must fit the request budget")
	}
	stored, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	saved.Chunks[1] = f.chunk("B")
	size := len(mustMutationJSON(t, saved.Chunks))
	if size+len(stored) <= c.MaxDataRequestBytes-1024 {
		t.Fatal("fixture must exercise the database formatting overhead")
	}
	if err := checkCSVRepairBudget(size, stored); err != nil {
		t.Fatalf("same-size repair rejected: %v", err)
	}
	saved.Chunks[1] = f.chunk("BB")
	assertImportProblem(t, checkCSVRepairBudget(len(mustMutationJSON(t, saved.Chunks)), stored), "request_too_large")
}

func TestMySQLManagedCSVRepair(t *testing.T) {
	testManagedCSVRepair(t, "mysql")
}

func TestPostgreSQLManagedCSVRepair(t *testing.T) {
	testManagedCSVRepair(t, "postgresql")
}

func testManagedCSVRepair(t *testing.T, driver string) {
	if os.Getenv("DATA_TEST_CSV_WORKER") != "1" {
		t.Skip("requires DATA_TEST_CSV_WORKER=1 and a dedicated disposable database")
	}
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	var occupied bool
	if err := engine.DB().QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM af_data_csv_imports)").Scan(&occupied); err != nil || occupied {
		t.Fatal("refusing to run the global CSV worker without an empty queue")
	}
	t.Run("EqualSize", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.cfg.ImportAndSnapshotTenantID = f.tenant
		f.input.MultiSource = true
		chunks, _ := csvRepairLimitChunks(t, f)
		f.submit(chunks...)
		// Completing the first chunk also rewrites the PostgreSQL plan via jsonb.
		f.step()
		f.step()
		failed := f.status("failed", 1)
		if failed.Error.Code != "constraint_conflict" {
			t.Fatal("expected a duplicate code in the second chunk")
		}
		path := "/" + f.id + "/failed-chunk"
		fix := c.CSVImportCorrection{Revision: failed.Revision, Chunk: f.chunk("BB")}
		if e := mutationDecode[c.Error](t, f.call("PUT", path, fix, 413)); e.Code != "request_too_large" {
			t.Fatalf("unexpected budget error: %s", e.Code)
		}
		if !reflect.DeepEqual(f.status("failed", 1), failed) {
			t.Fatal("oversized repair changed the failed job")
		}
		fix.Chunk = f.chunk("B")
		f.call("PUT", path, fix, 200)
		if queued := f.status("queued", 1); queued.Revision != failed.Revision+1 {
			t.Fatal("equal-sized repair did not advance the revision")
		}
		f.step()
		f.status("queued", 2)
		f.effects(3, "A", "B")
		f.call("DELETE", "/"+f.id, nil, 200)
	})
	t.Run("PlainEmptyLinks", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.cfg.ImportAndSnapshotTenantID = f.tenant
		f.submit(f.chunk("A", "A"))
		f.step()
		failed := f.status("failed", 0)
		fix := c.CSVImportCorrection{Revision: failed.Revision, Chunk: f.chunk("A", "B"), Links: &[]c.TransactionLinkCreate{}}
		f.call("PUT", "/"+f.id+"/failed-chunk", fix, 200)
		const query = "SELECT mapped_target IS NULL FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?"
		var plain bool
		if err := engine.DB().QueryRowContext(t.Context(), sourceBind(driver, query), f.tenant, f.owner, f.id).Scan(&plain); err != nil || !plain {
			t.Fatal("clearing absent links must preserve a plain managed target")
		}
		f.step()
		f.status("succeeded", 1)
		f.effects(2, "A", "B")
	})
	t.Run("Expired", func(t *testing.T) {
		f := newManagedCSVJob(t, engine)
		f.cfg.ImportAndSnapshotTenantID = f.tenant
		f.submit(f.chunk("A", "A"))
		f.step()
		failed := f.status("failed", 0)
		if failed.Error.Code != "constraint_conflict" {
			t.Fatal("expected an editable failed chunk")
		}
		h := newDataHandler(f.cfg)
		stmt := "UPDATE af_data_csv_imports SET expires_at=" + h.platformNow() + " WHERE tenant_id=? AND subject_id=? AND id=?"
		if _, err := engine.DB().ExecContext(t.Context(), h.platformBind(stmt), f.tenant, f.owner, f.id); err != nil {
			t.Fatalf("expire failed job: %T", err)
		}
		fix := c.CSVImportCorrection{Revision: failed.Revision, SkipClientKeys: []string{"2"}}
		f.call("PUT", "/"+c.NewID()+"/failed-chunk", fix, 404)
		if e := mutationDecode[c.Error](t, f.call("PUT", "/"+f.id+"/failed-chunk", fix, 409)); e.Code != "invalid_import_state" {
			t.Fatalf("unexpected expiry error: %s", e.Code)
		}
		if !reflect.DeepEqual(f.status("failed", 0), failed) {
			t.Fatal("expired repair changed the revision, progress or skipped rows")
		}
		f.step()
		f.status("expired", 0)
		f.effects(1)
	})
}

// Keep the two executed chunks small. The remaining rows fill the admission
// budget exactly, using HTML escaping to stay within the 255-character fields.
func csvRepairLimitChunks(t *testing.T, f *managedCSVJob) ([][]c.TransactionOperation, csvTargetPlan) {
	t.Helper()
	chunks := [][]c.TransactionOperation{f.chunk("A"), f.chunk("A")}
	for i := range 32 {
		rows := make([]c.TransactionOperation, c.MaxBulkWriteItems)
		for j := range rows {
			key := strconv.Itoa(i*len(rows) + j)
			rows[j] = transactionCreate(f.input.SchemaID, key, key)
			rows[j].SchemaETag = f.input.ETag
			rows[j].Values[testFieldDept] = raw("")
		}
		chunks = append(chunks, rows)
	}
	var plan csvTargetPlan
	for range chunks {
		plan.Chunks = append(plan.Chunks, csvChunkTarget{SchemaID: f.input.SchemaID, ETag: f.input.ETag})
	}
	limit := c.MaxDataRequestBytes - 1024 - len(mustMutationJSON(t, plan))
	left := limit - len(mustMutationJSON(t, chunks))
	for _, chunk := range chunks[2:] {
		for _, row := range chunk {
			for _, field := range []string{testFieldCode, testFieldDept} {
				n := min(left, 240*6)
				prefix := ""
				if field == testFieldCode {
					prefix = row.ClientKey
				}
				row.Values[field] = raw(prefix + strings.Repeat("&", n/6) + strings.Repeat("x", n%6))
				left -= n
			}
		}
	}
	if left != 0 || len(mustMutationJSON(t, chunks)) != limit {
		t.Fatal("could not construct an exact-limit CSV repair fixture")
	}
	return chunks, plan
}
