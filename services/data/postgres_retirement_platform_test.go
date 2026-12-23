package data

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLRetirementPlatform(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	for _, tc := range []struct {
		name      string
		dropPrice bool
	}{{"SingleColumn", false}, {"MultipleColumns", true}} {
		t.Run(tc.name, func(t *testing.T) {
			// Publish through Data and round-trip four rows with exact decimals,
			// NULLs and UTF-8 text before starting either migration.
			f := newPGAlterationFixture(t, engine, "string")
			ids := []string{f.note}
			if tc.dropPrice {
				ids = []string{testFieldPrice, f.note}
			}
			pgRetirementRoundTrip(f, ids)
		})
	}
}

func pgRetirementRoundTrip(f *pgAlterationFixture, ids []string) {
	t, db := f.t, f.engine.DB()
	t.Helper()
	live := f.initial
	check := managedMutationTest{t: t, db: db, postgres: true, d: live.Definition}
	col := func(id string) string { return pgManagedIdent(columnName(id)) }
	// A table-wide column removal must not affect a foreign tenant.
	other, otherID, otherTag := c.NewID(), c.NewID(), c.NewID()
	if _, err := db.ExecContext(t.Context(), "INSERT INTO "+f.table+" (tenant_id,id,etag,"+
		col(testFieldCode)+","+col(testFieldDept)+") VALUES ($1,$2,$3,'A','D1')", other, otherID, otherTag); err != nil {
		t.Fatalf("seed other tenant row: %T", err)
	}
	changes := len(f.rows)
	checkEffects := func() {
		t.Helper()
		n := len(f.rows)
		check.effects(n, changes, n, 0)
		if other != "" && check.count("SELECT COUNT(*) FROM "+f.table+" WHERE tenant_id=? AND id=? AND etag=?", other, otherID, otherTag) != 1 {
			t.Fatal("migration changed another tenant's row or ETag")
		}
	}
	request := func(next c.Definition) c.PrepareRequest {
		return c.PrepareRequest{OperationID: c.NewID(), Definition: next, PreviousDigest: live.Digest, Digest: digest(next)}
	}
	reject := func(next c.Definition, code string) {
		t.Helper()
		before, req := f.snapshot(live, "ready"), request(next)
		for _, phase := range []string{"preview", "prepare"} {
			f.publish(phase, req, 422, code)
			if f.snapshot(live, "ready") != before {
				t.Fatalf("%s changed the table after rejecting %s", phase, code)
			}
		}
	}
	publish := func(next c.Definition, impact []c.FieldRetirementImpact, statements ...string) {
		t.Helper()
		before, req := f.snapshot(live, "ready"), request(next)
		w := f.call("POST", "/internal/publications/preview", req, "", 200)
		preview := mutationDecode[c.PrepareResult](t, w)
		if preview.OperationID != req.OperationID || preview.Status != "preview" ||
			!slices.Equal(preview.FieldRetirement, impact) || !slices.Equal(preview.Statements, statements) {
			t.Fatalf("unexpected preview: impact %+v, SQL %v", preview.FieldRetirement, preview.Statements)
		}
		if f.snapshot(live, "ready") != before {
			t.Fatal("preview changed the ready gate, catalog or rows")
		}
		if got := f.publish("prepare", req, 200, "prepared"); !slices.Equal(got, statements) {
			t.Fatal("prepare differed from the previewed plan")
		}
		prepared := f.snapshot(req, "prepared")
		if prepared.indexNames != before.indexNames || len(statements) == 0 && prepared != before {
			t.Fatal("migration changed indexes or retirement modified stored data")
		}
		blocked := f.call("GET", f.path+"/"+f.rows[0].ID, nil, "", 409)
		if mutationDecode[c.Error](t, blocked).Code != "mapping_unavailable" {
			t.Fatal("prepared gate admitted the old definition")
		}
		f.publish("activate", req, 409, "publication_conflict")
		if len(f.publish("prepare", req, 200, "prepared")) != 0 || f.snapshot(req, "prepared") != prepared {
			t.Fatal("prepared replay repeated physical work")
		}
		f.activate(req)
		if f.snapshot(req, "ready") != prepared || len(f.publish("prepare", req, 200, "ready")) != 0 ||
			f.snapshot(req, "ready") != prepared {
			t.Fatal("activation or ready replay changed the prepared table")
		}
		live = req
		checkEffects()
	}

	retired := cloneMigrationDefinition(live.Definition)
	var impact []c.FieldRetirementImpact
	var drops []string
	for _, id := range ids {
		familyRetireField(&retired, id)
		impact = append(impact, c.FieldRetirementImpact{FieldID: id})
		drops = append(drops, "DROP COLUMN "+col(id))
	}
	removed := cloneMigrationDefinition(retired)
	for _, id := range ids {
		familyRemoveField(&removed, id)
	}
	reject(removed, "unsupported_migration") // No prior retirement.
	mixed := cloneMigrationDefinition(retired)
	mixed.Schema.Properties[0].Name = "新编码"
	reject(mixed, "unsupported_migration")

	// Even an UPDATE that preserves every visible value would change xmin.
	versions := func() string {
		t.Helper()
		var result string
		if err := db.QueryRowContext(t.Context(), "SELECT jsonb_object_agg(id,xmin::text)::text FROM "+f.table).Scan(&result); err != nil {
			t.Fatalf("read row versions: %T", err)
		}
		return result
	}
	before := versions()
	publish(retired, impact)
	if versions() != before {
		t.Fatal("retirement rewrote business rows")
	}
	for _, row := range f.rows {
		if !reflect.DeepEqual(f.read(row.ID), row) {
			t.Fatal("retirement changed public values or ETags")
		}
	}

	reject(removed, "physical_schema_changed")
	checkEffects()
	if _, err := db.ExecContext(t.Context(), "DELETE FROM "+f.table+" WHERE tenant_id=$1 AND id=$2", other, otherID); err != nil {
		t.Fatal(err)
	}
	other = ""
	unmarked := cloneMigrationDefinition(removed)
	unmarked.Schema.DroppedFieldIDs = nil
	reject(unmarked, "unsupported_migration")
	mixed = cloneMigrationDefinition(removed)
	mixed.Schema.Properties[0].Name = "新编码"
	reject(mixed, "unsupported_migration")
	publish(removed, impact,
		"ALTER TABLE "+f.table+" "+strings.Join(drops, ", "),
		"UPDATE "+f.table+` SET "etag"=gen_random_uuid()::text WHERE "tenant_id"=$1`)
	// Build follow-up requests from the persisted definition, including
	// its permanent reservations, independently of the Metadata stub.
	var body []byte
	var stored c.Definition
	err := db.QueryRowContext(t.Context(), `SELECT definition FROM public.af_data_gates
		WHERE tenant_id=$1 AND definition_id=$2 AND digest=$3 AND status='ready'`, f.tenant, removed.ID, live.Digest).Scan(&body)
	if err != nil || json.Unmarshal(body, &stored) != nil || stored.Schema == nil ||
		!slices.Equal(stored.Schema.DroppedFieldIDs, ids) || len(stored.Schema.InheritedDroppedFields) != 0 {
		t.Fatal("ready gate did not retain exactly the local deletion markers in order")
	}
	rows := make([]c.Instance, len(f.rows))
	for i, old := range f.rows {
		want := maps.Clone(old.Values)
		for _, id := range ids {
			delete(want, id)
		}
		got := f.read(old.ID)
		if got.ID != old.ID || got.ETag == old.ETag || !reflect.DeepEqual(got.Values, want) {
			t.Fatalf("removal lost retained values, exposed dropped fields or kept the old ETag on row %d", i)
		}
		rows[i] = got
	}

	// Keep the name, but only a new ID can be added. Removing the marker
	// alongside the addition must not bypass permanent ID reservation.
	reused := cloneMigrationDefinition(stored)
	note := c.Property{ID: f.note, Name: "备注", DataType: "string", Nullable: true}
	reused.Schema.Properties = append(reused.Schema.Properties, note)
	reject(reused, "invalid_inherited_drops")
	reused.Schema.DroppedFieldIDs = nil
	reject(reused, "unsupported_migration")
	path := f.path + "/" + rows[0].ID
	patch := func(field, value, stale string) {
		t.Helper()
		current := rows[0]
		req := c.WriteRequest{Values: map[string]json.RawMessage{field: raw(value)}}
		f.call("PATCH", path, req, stale, 412)
		updated := check.instance(f.call("PATCH", path, req, current.ETag, 200))
		want := maps.Clone(current.Values)
		want[field] = raw(value)
		if updated.ID != current.ID || updated.ETag == current.ETag ||
			!reflect.DeepEqual(updated.Values, want) || !reflect.DeepEqual(f.read(current.ID), updated) {
			t.Fatal("post-migration patch failed to round-trip")
		}
		rows[0] = updated
		changes++
	}
	patch(testFieldDept, "D3", f.rows[0].ETag)
	beforeAddition := rows[0].ETag
	note.ID = c.NewID()
	added := cloneMigrationDefinition(stored)
	added.Schema.Properties = append(added.Schema.Properties, note)
	publish(added, nil,
		"ALTER TABLE "+f.table+" ADD COLUMN "+col(note.ID)+` character varying(255) COLLATE "C"`,
		"UPDATE "+f.table+" SET "+col(note.ID)+`=$1,"etag"=gen_random_uuid()::text WHERE "tenant_id"=$2`)
	for i, old := range rows {
		want := maps.Clone(old.Values)
		want[note.ID] = raw(nil)
		got := f.read(old.ID)
		if got.ID != old.ID || got.ETag == old.ETag || !reflect.DeepEqual(got.Values, want) {
			t.Fatalf("addition revived removed data or failed to preserve row %d", i)
		}
		rows[i] = got
	}
	invalid := c.WriteRequest{Values: map[string]json.RawMessage{f.note: raw("旧字段")}}
	if w := f.call("PATCH", path, invalid, rows[0].ETag, 422); mutationDecode[c.Error](t, w).Code != "unknown_field" {
		t.Fatal("removed field ID still resolves on write")
	}
	patch(note.ID, "新备注", beforeAddition)
	values := maps.Clone(rows[0].Values)
	values[testFieldCode] = raw("E")
	f.create(c.WriteRequest{IdempotencyKey: c.NewID(), Values: values})
	check.effects(len(rows)+1, changes+1, len(rows)+1, 0)
}
