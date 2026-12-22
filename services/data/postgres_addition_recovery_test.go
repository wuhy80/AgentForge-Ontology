package data

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLManagedAdditionRecovery(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	h := &handler{cfg: Config{Engine: engine}}
	db := engine.DB()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	old := pgDDLTestSchema()
	old.TenantID = c.NewID()
	initial := c.PrepareRequest{OperationID: c.NewID(), Definition: old, Digest: digest(old)}
	table := "public." + pgManagedIdent(tableName(old.ID))
	// The isolated gate constraint is scoped to this synthetic tenant. Fire it
	// after ALTER, backfill and CREATE INDEX have all completed successfully.
	constraint := pgManagedIdent("test_gate_" + old.ID)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, stmt := range []string{"ALTER TABLE public.af_data_gates DROP CONSTRAINT IF EXISTS " + constraint, "DROP TABLE IF EXISTS " + table} {
			if _, err := db.ExecContext(cleanup, stmt); err != nil {
				t.Error("clean up addition recovery fixture")
			}
		}
		if _, err := db.ExecContext(cleanup, "DELETE FROM af_data_gates WHERE tenant_id=$1", old.TenantID); err != nil {
			t.Error("clean up addition gate")
		}
	})
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatalf("could not set up fixture (%s)", postgresErrorCode(err))
		}
	}
	reject := func(req c.PrepareRequest, step pgPublicationStep, code string) {
		t.Helper()
		var failure *apiError
		if _, err := h.postgresPublication(ctx, req, step); !errors.As(err, &failure) || failure.code != code {
			t.Fatalf("expected %s, got %T", code, err)
		}
	}
	add := func(field c.Property) c.PrepareRequest {
		next := old
		schema := *old.Schema
		schema.Properties = append(slices.Clone(schema.Properties), field)
		schema.Indexes = []c.Index{{ID: c.NewID(), Name: "新增索引", FieldIDs: []string{field.ID}}}
		next.Schema = &schema
		return c.PrepareRequest{OperationID: c.NewID(), Definition: next, Digest: digest(next), PreviousDigest: initial.Digest}
	}
	copyField := c.Property{ID: c.NewID(), Name: "复制", DataType: "string", Nullable: true, BackfillFromFieldID: old.Schema.Properties[0].ID}
	req := add(copyField)
	t.Run("NewTableRejectsCopy", func(t *testing.T) {
		bad := req
		bad.PreviousDigest = ""
		reject(bad, pgPreview, "invalid_schema_backfill")
		reject(bad, pgPrepare, "invalid_schema_backfill")
	})
	for _, step := range []pgPublicationStep{pgPrepare, pgActivate} {
		if _, err := h.postgresPublication(ctx, initial, step); err != nil {
			t.Fatal("publish original schema")
		}
	}
	tag := c.NewID()
	exec("INSERT INTO "+table+" (tenant_id,id,etag,"+pgManagedIdent(columnName(old.Schema.Properties[0].ID))+") VALUES ($1,$2,$3,$4)", old.TenantID, c.NewID(), tag, "same")
	spec, err := postgresManagedTable(req.Definition)
	if err != nil {
		t.Fatal("describe addition")
	}
	ix := "public." + pgManagedIdent(spec.indexes[1].name)
	t.Run("DriftAndNameConflict", func(t *testing.T) {
		exec("ALTER TABLE " + table + " ADD COLUMN unexpected int")
		reject(req, pgPreview, "physical_schema_changed")
		reject(req, pgPrepare, "physical_schema_changed")
		exec("ALTER TABLE " + table + " DROP COLUMN unexpected")
		exec("CREATE TABLE " + ix + " (placeholder int)")
		defer exec("DROP TABLE " + ix)
		reject(req, pgPreview, "unmanaged_table")
		reject(req, pgPrepare, "unmanaged_table")
	})
	t.Run("GateRollback", func(t *testing.T) {
		exec("ALTER TABLE public.af_data_gates ADD CONSTRAINT " + constraint + " CHECK (tenant_id <> '" + old.TenantID + "' OR status <> 'prepared') NOT VALID")
		defer exec("ALTER TABLE public.af_data_gates DROP CONSTRAINT " + constraint)
		if _, err := h.postgresPublication(ctx, req, pgPrepare); postgresErrorCode(err) != "23514" {
			t.Fatalf("expected gate check failure, got %T, state %s", err, postgresErrorCode(err))
		}
		var ok bool
		if err := db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NULL
			AND NOT EXISTS (SELECT FROM pg_catalog.pg_attribute WHERE attrelid=to_regclass($2) AND attname=$3 AND NOT attisdropped)
			AND EXISTS (SELECT FROM public.af_data_gates WHERE tenant_id=$4 AND digest=$5 AND status='ready' AND operation_id=$6)
			AND EXISTS (SELECT FROM `+table+` WHERE tenant_id=$4 AND etag=$7)`,
			ix, table, columnName(copyField.ID), old.TenantID, initial.Digest, initial.OperationID, tag).Scan(&ok); err != nil || !ok {
			t.Fatal("failed prepare left a physical change, a refreshed ETag or a new gate")
		}
	})
	t.Run("ConcurrentResume", func(t *testing.T) {
		var wg sync.WaitGroup
		var results [4]c.PrepareResult
		var failures [4]error
		start := make(chan struct{})
		for i := range results {
			wg.Go(func() { <-start; results[i], failures[i] = h.postgresPublication(ctx, req, pgPrepare) })
		}
		close(start)
		wg.Wait()
		applied := 0
		for i, res := range results {
			if failures[i] != nil || res.Status != "prepared" || res.OperationID != req.OperationID {
				t.Fatalf("concurrent prepare failed %T (%s)", failures[i], postgresErrorCode(failures[i]))
			}
			if len(res.Statements) > 0 {
				applied++
			}
		}
		if applied != 1 {
			t.Fatalf("expected one addition plan execution, got %d", applied)
		}
		other := req
		other.OperationID = c.NewID()
		reject(other, pgPrepare, "publication_busy")
		reject(initial, pgActivate, "publication_conflict")
		if _, err := h.postgresPublication(ctx, req, pgActivate); err != nil {
			t.Fatal("activate addition")
		}
		reject(other, pgPrepare, "publication_conflict")
		var got, copy string
		if err := db.QueryRowContext(ctx, "SELECT etag,"+pgManagedIdent(columnName(copyField.ID))+" FROM "+table+" WHERE tenant_id=$1", old.TenantID).Scan(&got, &copy); err != nil || got == tag || copy != "same" {
			t.Fatal("retry failed to refresh ETag and copy source")
		}
	})
}
