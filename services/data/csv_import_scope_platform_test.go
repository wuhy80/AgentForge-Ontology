package data

import (
	"context"
	"os"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedCSVScope(t *testing.T)      { testManagedCSVScope(t, "mysql") }
func TestPostgreSQLManagedCSVScope(t *testing.T) { testManagedCSVScope(t, "postgresql") }

func testManagedCSVScope(t *testing.T, driver string) {
	if os.Getenv("DATA_TEST_CSV_WORKER") != "1" {
		t.Skip("requires DATA_TEST_CSV_WORKER=1 and a dedicated disposable database")
	}
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	db := engine.DB()
	var occupied bool
	if err := db.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM af_data_csv_imports)").Scan(&occupied); err != nil || occupied {
		t.Fatal("refusing to test CSV tenant scope without an empty queue")
	}

	f := newManagedCSVJob(t, engine)
	foreign := newManagedCSVJob(t, engine)
	f.cfg.ImportAndSnapshotTenantID = f.tenant
	h := newDataHandler(f.cfg)
	// Reuse both job IDs across tenants so an update by ID alone is observable.
	expiredID, readyID := c.NewID(), c.NewID()
	past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	schedule := func(job *managedCSVJob, stmt string) {
		t.Helper()
		result, err := db.ExecContext(t.Context(), h.platformBind(stmt), past, job.tenant, job.owner, job.id)
		if err != nil {
			t.Fatalf("schedule CSV fixture: %T", err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatal("expected to reschedule exactly one CSV task")
		}
	}
	for _, job := range []*managedCSVJob{foreign, f} {
		job.id = expiredID
		job.submit(job.chunk("expired"))
		schedule(job, "UPDATE af_data_csv_imports SET expires_at=? WHERE tenant_id=? AND subject_id=? AND id=?")
		job.id = readyID
	}
	foreign.submit(foreign.chunk("foreign"))
	schedule(foreign, "UPDATE af_data_csv_imports SET retry_at=? WHERE tenant_id=? AND subject_id=? AND id=?")
	f.submit(f.chunk("local"))

	step := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		if err := h.processCSVImport(ctx); err != nil {
			t.Fatalf("tenant-scoped CSV worker failed: %T, SQL state %s", err, postgresErrorCode(err))
		}
	}
	step()
	f.status("succeeded", 1)
	f.id = expiredID
	f.status("expired", 0)
	f.effects(1, "local")

	// An empty local queue must not fall back to another tenant's ready job.
	step()
	foreign.status("queued", 0)
	foreign.id = expiredID
	foreign.status("queued", 0)
	foreign.effects(0)
	const untouched = `SELECT COUNT(*) FROM af_data_csv_imports
		WHERE tenant_id=? AND subject_id=? AND fingerprint=? AND chunk_data IS NOT NULL
		AND ((id=? AND expires_at=?) OR (id=? AND retry_at=?))`
	var count int
	err := db.QueryRowContext(t.Context(), h.platformBind(untouched), foreign.tenant, foreign.owner,
		sessionFingerprint(foreign.original), expiredID, past, readyID, past).Scan(&count)
	if err != nil || count != 2 {
		t.Fatal("worker cleared or rescheduled another tenant's CSV inputs")
	}
}
