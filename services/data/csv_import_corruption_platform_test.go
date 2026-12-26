package data

import (
	"context"
	"os"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func csvCorruptionTestEngine(t *testing.T, driver string) *storage.Engine {
	t.Helper()
	if os.Getenv("DATA_TEST_CSV_WORKER") != "1" {
		t.Skip("requires DATA_TEST_CSV_WORKER=1 and a dedicated disposable database")
	}
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	var occupied bool
	if err := engine.DB().QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM af_data_csv_imports)").Scan(&occupied); err != nil || occupied {
		t.Fatal("refusing to run the global CSV worker without an empty queue")
	}
	return engine
}

func csvCorruptPast(h *handler) string {
	if h.platformPostgres() {
		return h.platformNow() + " - INTERVAL '1 hour'"
	}
	return h.platformNow() + "-INTERVAL 1 HOUR"
}

func TestMySQLManagedCSVReconciliationDelay(t *testing.T) {
	testManagedCSVReconciliationDelay(t, "mysql")
}

func TestPostgreSQLManagedCSVReconciliationDelay(t *testing.T) {
	testManagedCSVReconciliationDelay(t, "postgresql")
}

func testManagedCSVReconciliationDelay(t *testing.T, driver string) {
	f := newManagedCSVJob(t, csvCorruptionTestEngine(t, driver))
	h := newDataHandler(f.cfg)
	f.submit(f.chunk("A"))
	badID, pending := f.id, digest(f.input.Chunks[0])
	db := f.cfg.Engine.DB()
	damage := `UPDATE af_data_csv_imports
		SET status='canceling',mapped_pending=?,mapped_target='{"chunks":[]}',retry_at=` + csvCorruptPast(h) + `
		WHERE tenant_id=? AND subject_id=? AND id=?`
	if _, err := db.ExecContext(t.Context(), h.platformBind(damage), pending, f.tenant, f.owner, badID); err != nil {
		t.Fatalf("damage pending CSV plan: %T", err)
	}
	f.id = c.NewID()
	f.submit(f.chunk("B"))

	// The first step must report the damaged plan without losing the intent
	// needed to reconcile a possible source commit.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := h.processCSVImport(ctx); err == nil {
		t.Fatal("worker silently ignored a corrupt pending CSV plan")
	}
	check := `SELECT status,fingerprint,mapped_pending,next_chunk,error_json IS NULL,retry_at>` + h.platformNow() + `
		FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?`
	var status, fingerprint, intent string
	var completed int
	var noFailure, delayed bool
	if err := db.QueryRowContext(ctx, h.platformBind(check), f.tenant, f.owner, badID).Scan(&status, &fingerprint, &intent, &completed, &noFailure, &delayed); err != nil {
		t.Fatalf("read pending CSV state: %T", err)
	}
	if status != "canceling" || fingerprint != sessionFingerprint(f.original) || intent != pending || completed != 0 || !noFailure {
		t.Fatal("corrupt plan changed the pending reconciliation state")
	}
	if !delayed {
		t.Fatal("pending reconciliation was not deferred")
	}
	f.status("queued", 0)
	f.effects(0)
	f.step()
	f.status("succeeded", 1)
	f.effects(1, "B")
}

func TestMySQLManagedCSVMissingMappedChunk(t *testing.T) {
	testManagedCSVMissingMappedChunk(t, "mysql")
}

func TestPostgreSQLManagedCSVMissingMappedChunk(t *testing.T) {
	testManagedCSVMissingMappedChunk(t, "postgresql")
}

func testManagedCSVMissingMappedChunk(t *testing.T, driver string) {
	f := newManagedCSVJob(t, csvCorruptionTestEngine(t, driver))
	h := newDataHandler(f.cfg)
	f.submit(f.chunk("A"))
	badID := f.id
	// A valid single-source target must not bypass the missing input check.
	// There is no pending source receipt to reconcile.
	target := mappedCSVTarget{SourceID: c.NewID(), Identity: digest(c.NewID())}
	damage := `UPDATE af_data_csv_imports
		SET mapped_target=?,chunk_data=NULL,retry_at=` + csvCorruptPast(h) + `
		WHERE tenant_id=? AND subject_id=? AND id=? AND status='queued' AND mapped_pending=''`
	db := f.cfg.Engine.DB()
	if _, err := db.ExecContext(t.Context(), h.platformBind(damage), string(mustMutationJSON(t, target)), f.tenant, f.owner, badID); err != nil {
		t.Fatalf("remove mapped CSV input: %T", err)
	}
	nextID := c.NewID()
	f.id = nextID
	f.submit(f.chunk("B"))
	f.step()
	f.id = badID
	failed := f.status("failed", 0)
	if failed.Error.Code != "invalid_csv_import" || failed.Error.ClientKey != "" {
		t.Fatal("missing mapped CSV input must fail without identifying an editable row")
	}
	var pending string
	const check = "SELECT mapped_pending FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?"
	if err := db.QueryRowContext(t.Context(), h.platformBind(check), f.tenant, f.owner, badID).Scan(&pending); err != nil || pending != "" {
		t.Fatal("missing CSV input must not create a source write intent")
	}
	f.effects(0)
	f.id = nextID
	f.status("queued", 0)
	f.step()
	f.status("succeeded", 1)
	f.effects(1, "B")
}

func TestPostgreSQLManagedCSVCorruptPlan(t *testing.T) {
	engine := csvCorruptionTestEngine(t, "postgresql")
	for _, tc := range []struct{ name, plan string }{
		{"NullChunk", `{"chunks":[null]}`},
		{"NumericOverflow", `{"chunks":[1e200000]}`},
		{"EscapedNUL", `{"chunks":["\u0000"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPostgreSQLManagedCSVCorruptPlan(t, newManagedCSVJob(t, engine), tc.plan)
		})
	}
}

func testPostgreSQLManagedCSVCorruptPlan(t *testing.T, f *managedCSVJob, plan string) {
	db := f.cfg.Engine.DB()
	setPlan := func(raw string) {
		t.Helper()
		// Bind the original JSON text. Both the large exponent and the escaped
		// zero are valid in a json column but cannot be converted to jsonb.
		const update = `UPDATE af_data_csv_imports SET mapped_target=$1::json
			WHERE tenant_id=$2 AND subject_id=$3 AND id=$4`
		if _, err := db.ExecContext(t.Context(), update, raw, f.tenant, f.owner, f.id); err != nil {
			t.Fatalf("set CSV plan: %T", err)
		}
	}

	// Keep a valid two-model directory on a canceled job. Filtering by the
	// secondary model must still find it while another job has a damaged plan.
	other, listedID := c.NewID(), f.id
	f.submit(f.chunk("X"), f.chunk("Y"))
	setPlan(string(mustMutationJSON(t, csvTargetPlan{Chunks: []csvChunkTarget{
		{SchemaID: f.input.SchemaID, ETag: f.input.ETag},
		{SchemaID: other, ETag: digest(other)},
	}})))
	f.call("DELETE", "/"+listedID, nil, 200)
	f.status("canceled", 0)
	checkList := func() {
		t.Helper()
		jobs := mutationDecode[[]c.CSVImportSummary](t, f.call("GET", "?schemaId="+other, nil, 200))
		if len(jobs) != 1 || jobs[0].ID != listedID || jobs[0].Status != "canceled" {
			t.Fatal("corrupt plan interfered with filtering by another model")
		}
	}
	failCorruptPlan := func() {
		t.Helper()
		f.id = c.NewID()
		f.submit(f.chunk("A"))
		setPlan(plan)
		checkList()
		f.step()
		failed := f.status("failed", 0)
		if failed.Error.Code != "invalid_csv_import" || failed.Error.ClientKey != "" {
			t.Fatal("corrupt CSV plan must fail without identifying an editable row")
		}
		f.effects(0)
	}

	failCorruptPlan()
	f.call("DELETE", "/"+f.id, nil, 200)
	f.status("canceled", 0)

	failCorruptPlan()
	expiringID := f.id
	const expire = `UPDATE af_data_csv_imports SET expires_at=statement_timestamp()-INTERVAL '1 hour'
		WHERE tenant_id=$1 AND subject_id=$2 AND id=$3`
	if _, err := db.ExecContext(t.Context(), expire, f.tenant, f.owner, expiringID); err != nil {
		t.Fatalf("expire corrupt CSV plan: %T", err)
	}
	// Expiration and selection of the next job happen in the same worker step.
	f.id = c.NewID()
	f.submit(f.chunk("B"))
	f.step()
	f.status("succeeded", 1)
	f.effects(1, "B")
	f.id = expiringID
	f.status("expired", 0)
	checkList()
}
