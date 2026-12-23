package data

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLRetirementRecovery(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	f := newPGAlterationFixture(t, engine, "string")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// Retire the two unindexed columns. Keep the original rows (including
	// NULLs, an exact decimal and multiline text) as the rollback baseline.
	before := f.snapshot(f.initial, "ready")
	retired := cloneMigrationDefinition(f.initial.Definition)
	for i, p := range retired.Schema.Properties {
		if p.ID == testFieldPrice || p.ID == f.note {
			retired.Schema.Properties[i].Deprecated = true
		}
	}
	retire := f.change(retired)
	if len(f.publish("prepare", retire, 200, "prepared")) != 0 {
		t.Fatal("retirement executed a physical migration")
	}
	f.activate(retire)
	if f.snapshot(retire, "ready") != before {
		t.Fatal("retirement changed rows, ETags or indexes")
	}

	next := cloneMigrationDefinition(retired)
	next.Schema.Properties = slices.DeleteFunc(next.Schema.Properties, func(p c.Property) bool { return p.Deprecated })
	next.Schema.DroppedFieldIDs = []string{testFieldPrice, f.note}
	remove := c.PrepareRequest{Definition: next, OperationID: c.NewID(), PreviousDigest: retire.Digest, Digest: digest(next)}
	pgRemovalRecoveryRollback(t, ctx, f, retire, remove, before)

	h := &handler{cfg: Config{Engine: engine}}
	var results [4]c.PrepareResult
	var failures [4]error
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range results {
		wg.Go(func() {
			<-start
			results[i], failures[i] = h.postgresPublication(ctx, remove, pgPrepare)
		})
	}
	close(start)
	wg.Wait()
	applied := 0
	for i, result := range results {
		if failures[i] != nil || result.OperationID != remove.OperationID || result.Status != "prepared" {
			t.Fatalf("concurrent removal retry %d: %T, state %s", i, failures[i], postgresErrorCode(failures[i]))
		}
		if plan := result.Statements; len(plan) > 0 {
			applied++
			if len(plan) != 2 || !strings.HasPrefix(plan[0], "ALTER TABLE "+f.table+" DROP COLUMN ") ||
				strings.Count(plan[0], "DROP COLUMN ") != 2 || strings.Contains(strings.ToUpper(plan[0]), "CASCADE") ||
				!strings.HasPrefix(plan[1], "UPDATE "+f.table+" ") {
				t.Fatal("expected one restricted two-column drop followed by one ETag refresh")
			}
		}
	}
	if applied != 1 {
		t.Fatalf("concurrent retries applied %d removal plans, want 1", applied)
	}
	prepared := f.snapshot(remove, "prepared")
	var tags map[string]string
	if prepared.indexNames != before.indexNames || json.Unmarshal([]byte(prepared.tags), &tags) != nil || len(tags) != len(f.rows) {
		t.Fatal("removal changed retained indexes or row identities")
	}
	for _, row := range f.rows {
		if tag := tags[row.ID]; !uuidPattern.MatchString(tag) || tag == row.ETag {
			t.Fatal("removal did not refresh every original row's ETag")
		}
	}

	// A stale activation still matches Metadata here, so the prepared
	// gate itself must reject the previous publication.
	other, stale := remove, remove
	other.OperationID = c.NewID()
	stale.PreviousDigest = f.initial.Digest
	f.publish("prepare", other, 409, "publication_busy")
	f.publish("prepare", stale, 409, "publication_conflict")
	f.publish("activate", retire, 409, "publication_conflict")
	f.publish("activate", remove, 409, "publication_conflict")
	if len(f.publish("prepare", remove, 200, "prepared")) != 0 || f.snapshot(remove, "prepared") != prepared {
		t.Fatal("stale request or prepared replay changed the removal")
	}
	f.activate(remove)
	f.publish("prepare", other, 409, "publication_conflict")
	f.publish("prepare", stale, 409, "publication_conflict")
	f.publish("activate", other, 409, "publication_conflict")
	if len(f.publish("activate", remove, 200, "ready")) != 0 ||
		len(f.publish("prepare", remove, 200, "ready")) != 0 || f.snapshot(remove, "ready") != prepared {
		t.Fatal("activation or ready replay repeated the removal")
	}
	for _, row := range f.rows {
		want := maps.Clone(row.Values)
		delete(want, testFieldPrice)
		delete(want, f.note)
		got := f.read(row.ID)
		if got.ID != row.ID || got.ETag != tags[row.ID] || !reflect.DeepEqual(got.Values, want) {
			t.Fatal("retried removal lost retained values or exposed a removed field")
		}
	}
	first := f.rows[0]
	patch := c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw("D3")}}
	w := f.call("PATCH", f.path+"/"+first.ID, patch, first.ETag, 412)
	if mutationDecode[c.Error](t, w).Code != "precondition_failed" || f.snapshot(remove, "ready") != prepared {
		t.Fatal("a pre-removal ETag did not protect the recovered rows")
	}
}

// Inject the fault on the gate, since user triggers on a managed business
// table would be rejected during catalog verification, before DROP COLUMN.
func pgRemovalRecoveryRollback(t *testing.T, ctx context.Context, f *pgAlterationFixture, retire, remove c.PrepareRequest, before pgAlterationState) {
	t.Helper()
	db := f.engine.DB()
	name := pgManagedIdent("pgRemovalRecovery_" + remove.OperationID)
	fn := "public." + name
	exec := func(stmt string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("install removal fault: %T, state %s", err, postgresErrorCode(err))
		}
	}
	var tags, definition string
	if err := db.QueryRowContext(ctx, "SELECT quote_literal($1::text), quote_literal($2::text)",
		before.tags, string(raw(remove.Definition))).Scan(&tags, &definition); err != nil {
		t.Fatalf("quote trigger arguments: %T", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, stmt := range []string{"DROP TRIGGER IF EXISTS " + name + " ON public.af_data_gates", "DROP FUNCTION IF EXISTS " + fn + "()"} {
			if _, err := db.ExecContext(cleanup, stmt); err != nil {
				t.Errorf("remove publication fault: %T, state %s", err, postgresErrorCode(err))
			}
		}
	}()

	// Only the intended failure has this SQLSTATE. Observe the uncommitted
	// catalog, all four ETags and the new definition inside the failing UPDATE.
	exec(`CREATE FUNCTION ` + fn + `() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		IF NEW.definition::jsonb IS DISTINCT FROM TG_ARGV[1]::jsonb
			OR EXISTS (SELECT FROM pg_catalog.pg_attribute WHERE attrelid='` + f.table + `'::regclass
				AND NOT attisdropped AND attname IN ('` + columnName(testFieldPrice) + `','` + columnName(f.note) + `'))
			OR EXISTS (SELECT FROM jsonb_each_text(TG_ARGV[0]::jsonb) AS saved(row_id, old_tag)
				LEFT JOIN ` + f.table + ` r ON r.tenant_id=NEW.tenant_id AND r.id=saved.row_id
				WHERE r.id IS NULL OR r.etag=saved.old_tag) THEN
			RAISE EXCEPTION 'incomplete removal at gate update';
		END IF;
		RAISE EXCEPTION 'injected removal gate failure' USING ERRCODE='P7711';
	END;
	$$`)
	exec(`CREATE TRIGGER ` + name + ` AFTER UPDATE ON public.af_data_gates FOR EACH ROW
		WHEN (NEW.tenant_id='` + f.tenant + `' AND NEW.definition_id='` + remove.Definition.ID + `'
			AND NEW.previous_digest='` + retire.Digest + `' AND NEW.digest='` + remove.Digest + `'
			AND NEW.operation_id='` + remove.OperationID + `' AND NEW.status='prepared')
		EXECUTE FUNCTION ` + fn + `(` + tags + `,` + definition + `)`)
	h := &handler{cfg: Config{Engine: f.engine}}
	if _, err := h.postgresPublication(ctx, remove, pgPrepare); postgresErrorCode(err) != "P7711" {
		t.Fatalf("expected injected post-removal gate failure, got %T, state %s", err, postgresErrorCode(err))
	}
	if f.snapshot(retire, "ready") != before {
		t.Fatal("failed removal did not restore the retired columns, data, ETags and indexes")
	}
}
