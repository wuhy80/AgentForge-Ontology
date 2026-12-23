package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLManagedAlterationRecovery(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	h := &handler{cfg: Config{Engine: engine}}
	db := engine.DB()
	for _, tc := range []struct {
		name                            string
		widenColumns, widenText, rebind bool
	}{
		{name: "WidenAndRebind", widenColumns: true, widenText: true, rebind: true},
		{name: "TextToLongtextOnly", widenText: true},
		{name: "RebindOnly", rebind: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			old := testDefinition()
			old.ID, old.TenantID, old.CategoryID, old.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
			old.Schema.Properties[1].Precision = 20
			note := c.Property{ID: c.NewID(), Name: "说明", DataType: "text", Nullable: true}
			old.Schema.Properties = append(old.Schema.Properties, note)
			old.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "查询索引", FieldIDs: []string{testFieldCode}}}
			next := cloneMigrationDefinition(old)
			if tc.widenColumns {
				next.Schema.Properties[0].DataType = "text"
				next.Schema.Properties[1].Precision = 30
				next.Schema.Properties[2].DataType = "longtext"
			}
			if tc.widenText {
				// Both map to PostgreSQL text. Only the gate and ETags distinguish this change.
				next.Schema.Properties[3].DataType = "longtext"
			}
			if tc.rebind {
				next.Schema.Indexes[0].FieldIDs = []string{testFieldPrice}
			}
			initial := c.PrepareRequest{OperationID: c.NewID(), Definition: old, Digest: digest(old)}
			req := c.PrepareRequest{OperationID: c.NewID(), Definition: next, Digest: digest(next), PreviousDigest: initial.Digest}
			spec := func(d c.Definition) pgManagedTable {
				t.Helper()
				s, err := postgresManagedTable(d)
				if err != nil || len(s.indexes) != 2 {
					t.Fatalf("invalid alteration fixture: %T", err)
				}
				return s
			}
			before, after := spec(old), spec(next)
			table := "public." + pgManagedIdent(before.name)
			index := "public." + pgManagedIdent(before.indexes[1].name)
			constraint := "test_alter_" + old.ID
			dropConstraint := "ALTER TABLE public.af_data_gates DROP CONSTRAINT IF EXISTS " + pgManagedIdent(constraint)
			armed := false
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if armed {
					if _, err := db.ExecContext(cleanup, dropConstraint); err != nil {
						t.Errorf("clean up alteration constraint: %T", err)
					}
				}
				if _, err := db.ExecContext(cleanup, "DROP TABLE IF EXISTS "+table); err != nil {
					t.Errorf("clean up alteration fixture: %T", err)
				}
				if _, err := db.ExecContext(cleanup, "DELETE FROM public.af_data_gates WHERE tenant_id=$1 AND definition_id=$2", old.TenantID, old.ID); err != nil {
					t.Errorf("clean up alteration gate: %T", err)
				}
			})
			exec := func(stmt string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
					t.Fatalf("alteration fixture: %T, state %s", err, postgresErrorCode(err))
				}
			}
			f := newPGAdditionClient(t, engine, old)
			f.publish("prepare", initial, 200, "prepared")
			f.activate(initial)
			col := func(id string) string { return pgManagedIdent(columnName(id)) }
			first, second := c.NewID(), c.NewID()
			exec("INSERT INTO "+table+" (tenant_id,id,etag,"+col(testFieldCode)+","+col(testFieldPrice)+","+col(testFieldDept)+","+col(note.ID)+`)
				VALUES ($1,$2,$3,'甲',9007199254740993.001,'D1','原文'), ($1,$4,$5,'乙',NULL,'D2',NULL)`,
				old.TenantID, first, c.NewID(), second, c.NewID())

			// Compare data separately from the two ETags. The index OID also catches
			// unnecessary drop/recreate on replay even if its new keys look correct.
			type state struct {
				values   string
				tags     [2]string
				indexOID int64
			}
			snapshot := func(gate c.PrepareRequest, status string, layout pgManagedTable) state {
				t.Helper()
				if err := engine.WithTx(ctx, func(tx *sql.Tx) error {
					return verifyPostgresManagedTable(ctx, tx, layout)
				}); err != nil {
					t.Fatalf("unexpected %s column or index layout: %T", status, err)
				}
				var got state
				var op, sum, previous, phase, signature string
				var body []byte
				err := db.QueryRowContext(ctx, `SELECT operation_id,digest,previous_digest,status,storage_signature,definition,
					(SELECT jsonb_agg(to_jsonb(r)-'etag' ORDER BY r.id)::text FROM `+table+` r),
					(SELECT etag FROM `+table+` WHERE tenant_id=$1 AND id=$3),
					(SELECT etag FROM `+table+` WHERE tenant_id=$1 AND id=$4), to_regclass($5)::oid::bigint
					FROM public.af_data_gates WHERE tenant_id=$1 AND definition_id=$2`,
					old.TenantID, old.ID, first, second, index).
					Scan(&op, &sum, &previous, &phase, &signature, &body, &got.values, &got.tags[0], &got.tags[1], &got.indexOID)
				if err != nil {
					t.Fatalf("read %s gate and rows: %T, state %s", status, err, postgresErrorCode(err))
				}
				var stored c.Definition
				if op != gate.OperationID || sum != gate.Digest || previous != gate.PreviousDigest || phase != status ||
					signature != storageSignature(gate.Definition) || json.Unmarshal(body, &stored) != nil || digest(stored) != gate.Digest {
					t.Fatalf("unexpected %s gate identity, definition or signature", status)
				}
				return got
			}
			original := snapshot(initial, "ready", before)

			// The prepared gate is written after DDL, ETag refresh and catalog
			// verification. Fail only this tenant's exact operation at that point.
			armed = true
			exec("ALTER TABLE public.af_data_gates ADD CONSTRAINT " + pgManagedIdent(constraint) +
				" CHECK (tenant_id <> '" + old.TenantID + "' OR operation_id <> '" + req.OperationID + "' OR status <> 'prepared') NOT VALID")
			_, err := h.postgresPublication(ctx, req, pgPrepare)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != constraint {
				t.Fatalf("expected injected prepared gate failure, got %T, state %s", err, postgresErrorCode(err))
			}
			if snapshot(initial, "ready", before) != original {
				t.Fatal("failed prepare did not restore the original index, values and ETags")
			}
			exec(dropConstraint)
			armed = false

			// A retry still has to verify the original catalog after rollback.
			rejectDrift := func(layout pgManagedTable) {
				t.Helper()
				drifted := snapshot(initial, "ready", layout)
				for _, phase := range []string{"preview", "prepare"} {
					f.publish(phase, req, 422, "physical_schema_changed")
					if snapshot(initial, "ready", layout) != drifted {
						t.Fatalf("%s modified the drifted table", phase)
					}
				}
			}
			if tc.widenColumns {
				drift := cloneMigrationDefinition(old)
				drift.Schema.Properties[1].Precision = 21
				alter := "ALTER TABLE " + table + " ALTER COLUMN " + col(testFieldPrice) + " TYPE numeric"
				exec(alter + "(21,3)")
				rejectDrift(spec(drift))
				exec(alter + "(20,3)")
			}
			if tc.rebind {
				// Same index ID and name, already on the requested key, but the
				// original ready gate never authorized this physical change.
				drift := cloneMigrationDefinition(old)
				drift.Schema.Indexes = next.Schema.Indexes
				switched := spec(drift)
				exec("DROP INDEX " + index)
				exec(switched.statements()[1])
				rejectDrift(switched)
				exec("DROP INDEX " + index)
				exec(before.statements()[1])
			}
			restored := snapshot(initial, "ready", before)
			if restored.values != original.values || restored.tags != original.tags {
				t.Fatal("drift rejection changed the original values or ETags")
			}

			replay := func(status string, wantPlans int) {
				t.Helper()
				var results [4]c.PrepareResult
				var failures [4]error
				var wg sync.WaitGroup
				start := make(chan struct{})
				for i := range results {
					wg.Go(func() {
						<-start
						results[i], failures[i] = h.postgresPublication(ctx, req, pgPrepare)
					})
				}
				close(start)
				wg.Wait()
				plans := 0
				for i, result := range results {
					if failures[i] != nil || result.OperationID != req.OperationID || result.Status != status {
						t.Fatalf("concurrent %s retry: %T, state %s", status, failures[i], postgresErrorCode(failures[i]))
					}
					if len(result.Statements) > 0 {
						plans++
					}
				}
				if plans != wantPlans {
					t.Fatalf("%s retries executed %d alteration plans, want %d", status, plans, wantPlans)
				}
			}
			replay("prepared", 1)
			prepared := snapshot(req, "prepared", after)
			if prepared.values != original.values {
				t.Fatal("retry lost or changed stored data")
			}
			refresh := tc.widenColumns || tc.widenText
			for i, tag := range prepared.tags {
				if !uuidPattern.MatchString(tag) || (tag != original.tags[i]) != refresh {
					t.Fatal("retry must refresh each ETag only for widening")
				}
			}
			if tc.widenColumns {
				// With Metadata already on the new digest, both replay and activation
				// must reject drift without releasing or rewriting the prepared gate.
				f.current.Store(&c.CurrentDefinition{Definition: next, ETag: req.Digest, Status: "active"})
				drift := cloneMigrationDefinition(next)
				drift.Schema.Properties[2].Required, drift.Schema.Properties[2].Nullable = false, true
				alter := "ALTER TABLE " + table + " ALTER COLUMN " + col(testFieldDept)
				exec(alter + " DROP NOT NULL")
				for _, phase := range []string{"prepare", "activate"} {
					f.publish(phase, req, 422, "physical_schema_changed")
					if snapshot(req, "prepared", spec(drift)) != prepared {
						t.Fatalf("%s changed the prepared data or index despite drift", phase)
					}
				}
				exec(alter + " SET NOT NULL")
			}
			other := req
			other.OperationID = c.NewID()
			f.publish("prepare", other, 409, "publication_busy")
			replay("prepared", 0)
			if snapshot(req, "prepared", after) != prepared {
				t.Fatal("prepared replay repeated the alteration")
			}
			f.activate(req)
			f.publish("prepare", other, 409, "publication_conflict")
			replay("ready", 0)
			if snapshot(req, "ready", after) != prepared {
				t.Fatal("activation or ready replay repeated the alteration")
			}
		})
	}
}
