package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func TestPostgreSQLManagedAlteration(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	largePrice := strings.Repeat("9", 35) + ".987"
	longValue := strings.Repeat("x", c.MaxTextBytes+1)

	for _, tc := range []struct{ name, from, to, value string }{
		{"StringToText", "string", "text", strings.Repeat("字", 256)},
		{"StringToLongtext", "string", "longtext", longValue},
		// Both logical types use PostgreSQL text. Only the gate, ETags and
		// accepted byte limit can distinguish this change from a no-op.
		{"TextToLongtext", "text", "longtext", longValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPGAlterationFixture(t, engine, tc.from)
			next := cloneMigrationDefinition(f.initial.Definition)
			next.Schema.Properties[3].DataType = tc.to
			f.apply(next, true, map[string]json.RawMessage{f.note: raw(tc.value)})
		})
	}

	t.Run("DecimalPrecision", func(t *testing.T) {
		f := newPGAlterationFixture(t, engine, "string")
		next := cloneMigrationDefinition(f.initial.Definition)
		next.Schema.Properties[1].Precision = 19
		f.reject(next, "unsupported_migration")
		next.Schema.Properties[1].Precision = 38
		next.Schema.Properties[1].Scale = 4
		f.reject(next, "unsupported_migration")
		next.Schema.Properties[1].Scale = 3
		f.apply(next, true, map[string]json.RawMessage{testFieldPrice: raw(largePrice)})
	})

	for _, tc := range []struct {
		name  string
		widen bool
	}{{"RebindIndexes", false}, {"Combined", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPGAlterationFixture(t, engine, "string")
			next := cloneMigrationDefinition(f.initial.Definition)
			patch := map[string]json.RawMessage{f.note: raw("新备注")}
			if tc.widen {
				// The old unique key must release code as it becomes unindexable.
				// The new unique key must use the widened numeric column.
				next.Schema.Properties[0].DataType = "text"
				next.Schema.Properties[1].Precision = 38
				patch = map[string]json.RawMessage{testFieldCode: raw(strings.Repeat("编", 256)), testFieldPrice: raw(largePrice)}
			}
			// A and C duplicate (department, note). The same pair is legal
			// when it becomes the ordinary index instead of the unique one.
			next.Schema.Indexes[0].FieldIDs = []string{testFieldDept, f.note}
			next.Schema.Indexes[1].FieldIDs = []string{testFieldPrice, testFieldDept}
			f.reject(next, "migration_unique_conflict")
			next.Schema.Indexes[0].FieldIDs = []string{testFieldDept, testFieldPrice}
			next.Schema.Indexes[1].FieldIDs = []string{testFieldDept, f.note}
			bad := cloneMigrationDefinition(next)
			bad.Schema.Indexes[0].Unique = false
			f.reject(bad, "unsupported_migration")
			bad = cloneMigrationDefinition(next)
			bad.Schema.Indexes[1].ID = c.NewID()
			f.reject(bad, "unsupported_migration")

			// B and C already share (D1, NULL). The old unique code must
			// still reject D until activation, then another NULL is allowed.
			reused := f.write("D", "D1", nil, "重复")
			f.conflict(reused)
			f.apply(next, tc.widen, patch)
			reused.IdempotencyKey = c.NewID()
			f.create(reused)
			f.conflict(f.write("E", "D2", pgAlterationPrice, nil))
			f.checkReboundKey()
		})
	}
}

const pgAlterationPrice = "9007199254740993.001"

type pgAlterationFixture struct {
	*pgAdditionClient
	engine            *storage.Engine
	initial           c.PrepareRequest
	table, path, note string
	rows              []c.Instance
}

func newPGAlterationFixture(t *testing.T, engine *storage.Engine, noteType string) *pgAlterationFixture {
	t.Helper()
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	d.Schema.Properties[1].Precision = 20
	note := c.Property{ID: c.NewID(), Name: "备注", DataType: noteType, Nullable: true}
	d.Schema.Properties = append(d.Schema.Properties, note)
	d.Schema.Indexes = []c.Index{
		{ID: c.NewID(), Name: "唯一键", Unique: true, FieldIDs: []string{testFieldCode}},
		{ID: c.NewID(), Name: "检索键", FieldIDs: []string{testFieldDept}},
	}
	f := &pgAlterationFixture{
		pgAdditionClient: newPGAdditionClient(t, engine, d),
		engine:           engine,
		initial:          c.PrepareRequest{OperationID: c.NewID(), Definition: d, Digest: digest(d)},
		table:            "public." + pgManagedIdent(tableName(d.ID)),
		path:             "/data/schemas/" + d.ID + "/instances",
		note:             note.ID,
	}
	f.publish("prepare", f.initial, 200, "prepared")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		db := engine.DB()
		if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+f.table); err != nil {
			t.Error("could not remove alteration test table")
		}
		for _, name := range []string{"af_data_record_notices", "af_data_record_follows", "af_data_record_history",
			"af_data_outbox", "af_data_write_receipts", "af_data_idempotency", "af_data_schema_migrations", "af_data_gates"} {
			if _, err := db.ExecContext(ctx, "DELETE FROM public."+name+" WHERE tenant_id=$1", d.TenantID); err != nil {
				t.Errorf("could not clean up %s", name)
			}
		}
	})
	f.activate(f.initial)
	f.rows = []c.Instance{
		f.create(f.write("A", "D1", pgAlterationPrice, "重复")),
		f.create(f.write("B", "D1", nil, nil)),
		f.create(f.write("C", "D1", nil, "重复")),
		f.create(f.write("D", "D2", pgAlterationPrice, "保留'原值\n第二行")),
	}
	return f
}

func (f *pgAlterationFixture) write(code, dept string, price, note any) c.WriteRequest {
	return c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{
		testFieldCode: raw(code), testFieldDept: raw(dept), testFieldPrice: raw(price), f.note: raw(note),
	}}
}

func (f *pgAlterationFixture) conflict(req c.WriteRequest) {
	f.t.Helper()
	w := f.call("POST", f.path, req, "", 409)
	if mutationDecode[c.Error](f.t, w).Code != "constraint_conflict" {
		f.t.Fatal("expected the active unique key to reject a duplicate")
	}
}

func (f *pgAlterationFixture) create(req c.WriteRequest) c.Instance {
	f.t.Helper()
	row := mutationDecode[c.Instance](f.t, f.call("POST", f.path, req, "", 201))
	if !reflect.DeepEqual(row.Values, req.Values) || !reflect.DeepEqual(f.read(row.ID), row) {
		f.t.Fatal("created values or ETag did not round-trip")
	}
	return row
}

func (f *pgAlterationFixture) read(id string) c.Instance {
	f.t.Helper()
	check := managedMutationTest{t: f.t, d: f.initial.Definition}
	return check.instance(f.call("GET", f.path+"/"+id, nil, "", 200))
}

// Two rows now have code D. The original index ID must resolve only the
// new composite key and update the existing D2 row.
func (f *pgAlterationFixture) checkReboundKey() {
	t := f.t
	t.Helper()
	row := f.read(f.rows[3].ID)
	req := c.UpsertRequest{
		IdempotencyKey: c.NewID(),
		Match: c.WriteMatch{IndexID: f.initial.Definition.Schema.Indexes[0].ID,
			Values: map[string]json.RawMessage{testFieldCode: raw("D")}},
		Values: map[string]json.RawMessage{f.note: raw("按新键更新")},
	}
	path := f.path + "/upsert"
	if w := f.call("POST", path, req, row.ETag, 422); mutationDecode[c.Error](t, w).Code != "invalid_match" {
		t.Fatal("old fields still accepted for the rebound unique index")
	}
	req.IdempotencyKey = c.NewID()
	req.Match.Values = map[string]json.RawMessage{testFieldDept: raw("D2"), testFieldPrice: raw(pgAlterationPrice)}
	result := mutationDecode[c.WriteResult](t, f.call("POST", path, req, row.ETag, 200))
	got := f.read(row.ID)
	if result.Outcome != "updated" || result.ID != row.ID || result.ETag == row.ETag || got.ETag != result.ETag ||
		!reflect.DeepEqual(got.Values[f.note], req.Values[f.note]) {
		t.Fatal("upsert did not resolve the original index ID against the new fields")
	}
}

type pgAlterationState struct{ values, tags, indexNames string }

// Check the catalog and the gate independently of the Metadata stub, even
// while the prepared gate prevents reads through the public API.
func (f *pgAlterationFixture) snapshot(req c.PrepareRequest, status string) pgAlterationState {
	t, ctx := f.t, f.t.Context()
	t.Helper()
	spec := checkPGManagedDDL(t, req.Definition)
	if err := f.engine.WithTx(ctx, func(tx *sql.Tx) error {
		return verifyPostgresManagedTable(ctx, tx, spec)
	}); err != nil {
		t.Fatalf("catalog does not match the %s definition: %T", status, err)
	}
	var state pgAlterationState
	var body []byte
	var stored c.Definition
	err := f.engine.DB().QueryRowContext(ctx, `SELECT definition,
		(SELECT jsonb_agg(to_jsonb(r)-'etag' ORDER BY r.id)::text FROM `+f.table+` r),
		(SELECT jsonb_object_agg(id,etag)::text FROM `+f.table+`),
		(SELECT string_agg(indexname::text,',' ORDER BY indexname) FROM pg_catalog.pg_indexes
		 WHERE schemaname='public' AND tablename=$1)
		FROM public.af_data_gates WHERE tenant_id=$2 AND definition_id=$3 AND operation_id=$4
		AND digest=$5 AND previous_digest=$6 AND status=$7 AND storage_signature=$8`,
		spec.name, f.tenant, req.Definition.ID, req.OperationID, req.Digest, req.PreviousDigest, status, storageSignature(req.Definition)).
		Scan(&body, &state.values, &state.tags, &state.indexNames)
	if err != nil || json.Unmarshal(body, &stored) != nil || digest(stored) != req.Digest {
		t.Fatalf("missing rows or mismatched %s gate: %T", status, err)
	}
	return state
}

func (f *pgAlterationFixture) change(next c.Definition) c.PrepareRequest {
	return c.PrepareRequest{Definition: next, OperationID: c.NewID(), PreviousDigest: f.initial.Digest, Digest: digest(next)}
}

func (f *pgAlterationFixture) reject(next c.Definition, code string) {
	f.t.Helper()
	before, req := f.snapshot(f.initial, "ready"), f.change(next)
	for _, phase := range []string{"preview", "prepare"} {
		f.publish(phase, req, 422, code)
		if f.snapshot(f.initial, "ready") != before {
			f.t.Fatalf("%s changed the original table after rejecting %s", phase, code)
		}
	}
}

func (f *pgAlterationFixture) apply(next c.Definition, rotate bool, values map[string]json.RawMessage) {
	t := f.t
	t.Helper()
	first := f.rows[0]
	path, patch := f.path+"/"+first.ID, c.WriteRequest{Values: values}
	if rotate {
		w := f.call("PATCH", path, patch, first.ETag, 422)
		if mutationDecode[c.Error](t, w).Code != "invalid_value" {
			t.Fatal("expected the original value limit to reject the wider value")
		}
	}
	before, req := f.snapshot(f.initial, "ready"), f.change(next)
	plan := f.publish("preview", req, 200, "preview")
	if len(plan) == 0 || f.snapshot(f.initial, "ready") != before {
		t.Fatal("expected a nonempty preview without physical or gate changes")
	}
	if applied := f.publish("prepare", req, 200, "prepared"); !slices.Equal(applied, plan) {
		t.Fatal("prepare did not apply the previewed statements")
	}
	prepared := f.snapshot(req, "prepared")
	if prepared.values != before.values || prepared.indexNames != before.indexNames || (prepared.tags != before.tags) != rotate {
		t.Fatal("prepare changed retained values, index names or the expected ETag behavior")
	}
	if blocked := f.call("GET", path, nil, "", 409); mutationDecode[c.Error](t, blocked).Code != "mapping_unavailable" {
		t.Fatal("prepared gate did not block the old definition")
	}
	f.activate(req)
	if f.snapshot(req, "ready") != prepared {
		t.Fatal("activation changed the prepared rows or indexes")
	}
	var current c.Instance
	for i, old := range f.rows {
		got := f.read(old.ID)
		if got.ID != old.ID || !reflect.DeepEqual(got.Values, old.Values) || (got.ETag != old.ETag) != rotate {
			t.Fatalf("row %d lost its identity, values or expected ETag behavior", i)
		}
		if i == 0 {
			current = got
		}
	}
	if rotate {
		f.call("PATCH", path, patch, first.ETag, 412)
	}
	updated := mutationDecode[c.Instance](t, f.call("PATCH", path, patch, current.ETag, 200))
	want := maps.Clone(first.Values)
	maps.Copy(want, values)
	if updated.ETag == current.ETag || !reflect.DeepEqual(updated.Values, want) || !reflect.DeepEqual(f.read(first.ID), updated) {
		t.Fatal("post-activation write did not round-trip exactly with a fresh ETag")
	}
}
