package data

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Read storage independently of Metadata, including while the gates are closed.
// xmin catches even an UPDATE that writes the same values and ETag back.
func pgFamilyCopySnapshot(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, target bool) map[string]string {
	t.Helper()
	ctx, db := t.Context(), f.engine.DB()
	state := map[string]string{}
	for _, member := range m.Members {
		d, want := member.Previous.Definition, member.Previous.ETag
		if target {
			d, want = member.Definition, member.Digest
		}
		spec := checkPGManagedDDL(t, d)
		if err := f.engine.WithTx(ctx, func(tx *sql.Tx) error {
			return verifyPostgresManagedTable(ctx, tx, spec)
		}); err != nil {
			t.Fatalf("unexpected catalog for %s: %v", d.ID, err)
		}
		table := "public." + pgManagedIdent(spec.name)
		var body []byte
		var stored c.Definition
		var snapshot string
		err := db.QueryRowContext(ctx, `SELECT definition, jsonb_build_array(
			(SELECT jsonb_agg(jsonb_build_array(r.xmin::text,to_jsonb(r)) ORDER BY r.id)
			 FROM `+table+` r WHERE r.tenant_id=$1),
			(SELECT jsonb_agg(indexrelid::bigint ORDER BY indexrelid)
			 FROM pg_catalog.pg_index WHERE indrelid=to_regclass($2)))::text
			FROM public.af_data_gates WHERE tenant_id=$1 AND definition_id=$3 AND digest=$4`,
			f.p.TenantID, table, d.ID, want).Scan(&body, &snapshot)
		if err != nil || json.Unmarshal(body, &stored) != nil || digest(stored) != want {
			t.Fatalf("missing or incorrect gate definition for %s: %v", d.ID, err)
		}
		state[d.ID] = snapshot
	}
	for _, table := range []string{"af_data_record_history", "af_data_outbox"} {
		var count string
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM public."+table+" WHERE tenant_id=$1", f.p.TenantID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		state[table] = count
	}
	return state
}

func pgFamilyCopyUnchanged(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, before map[string]string) {
	t.Helper()
	familyTestStatus(t, f, m, "ready")
	if !maps.Equal(before, pgFamilyCopySnapshot(t, f, m, false)) {
		t.Fatal("preview or failed prepare changed a member, history or outbox")
	}
	var pending bool
	err := f.engine.DB().QueryRowContext(t.Context(), `SELECT
		EXISTS (SELECT FROM public.af_data_schema_families WHERE tenant_id=$1 AND operation_id=$2)
		OR EXISTS (SELECT FROM public.af_data_schema_family_members WHERE tenant_id=$1)
		OR EXISTS (SELECT FROM public.af_data_schema_migrations WHERE tenant_id=$1 AND status IN ('preparing','prepared'))`,
		f.p.TenantID, m.OperationID).Scan(&pending)
	if err != nil || pending {
		t.Fatalf("preview or failed prepare left a family receipt or reservation: %v", err)
	}
}

func pgFamilyCopyStep(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, action, want string) c.SchemaFamilyMigrationResult {
	t.Helper()
	w := familyTestCall(t, f, "/internal/schema-families/"+action, m)
	familyTestExpect(t, w, 200)
	result := mutationDecode[c.SchemaFamilyMigrationResult](t, w)
	if result.OperationID != m.OperationID || result.Status != want || len(result.Members) != len(m.Members) {
		t.Fatalf("%s: expected the full family in %s, got %s with %d members", action, want, result.Status, len(result.Members))
	}
	expected := map[string]string{}
	for _, item := range m.Members {
		expected[item.Definition.ID] = item.Digest
	}
	for _, member := range result.Members {
		if member.Status != want || member.ETag == "" || member.ETag != expected[member.DefinitionID] {
			t.Fatalf("%s: wrong identity, digest or status for %s", action, member.DefinitionID)
		}
		delete(expected, member.DefinitionID)
		if m.ChangeKind == c.SchemaFamilyMetadataV1 && len(member.Statements) != 0 {
			t.Fatalf("metadata %s scheduled physical work", action)
		}
	}
	if want != "preview" {
		familyTestStatus(t, f, m, want)
	}
	return result
}

func pgFamilyCopyPublish(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, before map[string]string) {
	t.Helper()
	pgFamilyCopyStep(t, f, m, "prepare", "prepared")
	prepared := pgFamilyCopySnapshot(t, f, m, true)
	if m.ChangeKind == c.SchemaFamilyMetadataV1 && !maps.Equal(before, prepared) {
		t.Fatal("metadata prepare rewrote records, ETags or indexes")
	}
	for _, table := range []string{"af_data_record_history", "af_data_outbox"} {
		if prepared[table] != before[table] {
			t.Fatalf("prepare produced business entries in %s", table)
		}
	}
	pgFamilyCopyStep(t, f, m, "prepare", "prepared")
	// Only the grandchild is still on the old Metadata definition.
	stale := f.children[2]
	familyTestSetCurrent(f, m)
	f.children[2], f.defs[stale.Definition.ID] = stale, stale
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 409)
	familyTestStatus(t, f, m, "prepared")
	if !maps.Equal(prepared, pgFamilyCopySnapshot(t, f, m, true)) {
		t.Fatal("prepare replay or rejected activation changed prepared storage")
	}
	familyTestSetCurrent(f, m)
	pgFamilyCopyStep(t, f, m, "activate", "ready")
	pgFamilyCopyStep(t, f, m, "prepare", "ready")
	pgFamilyCopyStep(t, f, m, "activate", "ready")
	if !maps.Equal(prepared, pgFamilyCopySnapshot(t, f, m, true)) {
		t.Fatal("activation or replay changed rows, ETags, indexes, history or outbox")
	}
}

func pgFamilyCopySeed(t *testing.T, f *subtypeFixture, ops ...c.TransactionOperation) {
	t.Helper()
	result := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: ops}, false, 200)
	if !result.Committed || len(result.Results) != len(ops) {
		t.Fatalf("could not seed family: %+v", result.Error)
	}
}

func TestPostgreSQLSchemaFamilyCopyValuesAndETags(t *testing.T) {
	f := newPGFamilyFixture(t)
	var ops []c.TransactionOperation
	prices := []string{"9007199254740993.001", "0.002", "123.450"}
	for i, child := range f.children {
		code := fmt.Sprintf("设备⚙️%d", i)
		valued := transactionCreate(child.Definition.ID, fmt.Sprintf("value-%d", i), code+"-0")
		valued.Values[testFieldPrice] = raw(prices[i])
		empty := transactionCreate(child.Definition.ID, fmt.Sprintf("null-%d", i), code+"-1")
		ops = append(ops, valued, empty)
	}
	pgFamilyCopySeed(t, f, ops...)
	query := c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true,
		Select: []string{testFieldCode, testFieldPrice}, OrderBy: []c.Order{{Field: testFieldCode, Direction: "asc"}}, Page: c.Page{Limit: 10}}
	original := f.queryPages(t, query, len(ops))
	text, price := c.NewID(), c.NewID()
	m := familyChangeManifest(t, f, c.SchemaFamilyCopyV1, func(d *c.Definition) {
		familyCopyTargets(d, text, price)
	})
	before := pgFamilyCopySnapshot(t, f, m, false)
	preview := pgFamilyCopyStep(t, f, m, "preview", "preview")
	for _, member := range preview.Members {
		plan := strings.Join(member.Statements, " ")
		for _, field := range []string{testFieldCode, testFieldPrice, text, price} {
			if !strings.Contains(plan, columnName(field)) {
				t.Fatalf("copy preview for %s omitted field %s", member.DefinitionID, field)
			}
		}
	}
	pgFamilyCopyUnchanged(t, f, m, before)

	// Fail the last prepared gate inside the family transaction. No member
	// should retain a column, a new row version or a pending receipt.
	func() {
		operation := m.Members[len(m.Members)-1].OperationID
		constraint := pgManagedIdent("test_family_copy_" + operation)
		const alter = "ALTER TABLE public.af_data_gates "
		if _, err := f.engine.DB().ExecContext(t.Context(), alter+"ADD CONSTRAINT "+constraint+
			" CHECK (operation_id <> '"+operation+"' OR status <> 'prepared') NOT VALID"); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := f.engine.DB().Exec(alter + "DROP CONSTRAINT " + constraint); err != nil {
				t.Error(err)
			}
		}()
		w := familyTestCall(t, f, "/internal/schema-families/prepare", m)
		if w.Code < 500 || w.Code >= 600 || mutationDecode[c.Error](t, w).Code == "schema_family_rejected" {
			t.Fatalf("gate failure must be a storage failure, got %d: %s", w.Code, w.Body)
		}
	}()
	pgFamilyCopyUnchanged(t, f, m, before)
	pgFamilyCopyPublish(t, f, m, before)

	query.Select = append(query.Select, text, price)
	for i, row := range f.queryPages(t, query, len(ops)) {
		old := original[i]
		if row.SchemaID != ops[i].SchemaID || row.SchemaID != old.SchemaID || row.ID != old.ID ||
			old.ETag == "" || row.ETag == "" || row.ETag == old.ETag {
			t.Fatalf("row %d lost its concrete identity or did not refresh its ETag", i)
		}
		wantText, wantPrice := string(ops[i].Values[testFieldCode]), "null"
		if v, ok := ops[i].Values[testFieldPrice]; ok {
			wantPrice = string(v)
		}
		if string(row.Values[testFieldCode]) != wantText || string(row.Values[text]) != wantText ||
			string(row.Values[testFieldPrice]) != wantPrice || string(row.Values[price]) != wantPrice {
			t.Fatalf("row %d mixed source, copy, exact decimal or NULL values", i)
		}
	}
	stale := original[len(original)-1]
	update := c.TransactionOperation{SchemaID: stale.SchemaID, Operation: "update", ClientKey: "stale", ID: stale.ID,
		IfMatch: fmt.Sprintf("%q", stale.ETag), Values: map[string]json.RawMessage{testFieldDept: raw("D2")}}
	result := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{update}}, false, 200)
	if result.Committed || result.Error == nil || result.Error.Code != "precondition_failed" {
		t.Fatal("a pre-copy ETag must no longer authorize an update")
	}
}

func TestPostgreSQLSchemaFamilyCopyUniqueConflict(t *testing.T) {
	f := newPGFamilyFixture(t)
	grandchild := f.children[2].Definition.ID
	pgFamilyCopySeed(t, f, transactionCreate(grandchild, "first", "重复编码"), transactionCreate(grandchild, "second", "重复编码"))
	text, price := c.NewID(), c.NewID()
	m := familyChangeManifest(t, f, c.SchemaFamilyCopyV1, func(d *c.Definition) {
		familyCopyTargets(d, text, price)
		d.Schema.Indexes = append(d.Schema.Indexes, c.Index{ID: c.NewID(), Name: "复制编码唯一", Unique: true, FieldIDs: []string{text}})
	})
	before := pgFamilyCopySnapshot(t, f, m, false)
	for _, action := range []string{"preview", "prepare"} {
		w := familyTestCall(t, f, "/internal/schema-families/"+action, m)
		familyTestExpect(t, w, 422)
		if action == "prepare" && mutationDecode[c.Error](t, w).Code != "schema_family_rejected" {
			t.Fatal("duplicate grandchild values were not rejected during preflight")
		}
		pgFamilyCopyUnchanged(t, f, m, before)
	}
}

func TestPostgreSQLSchemaFamilyMetadataNamesAndVirtualFormula(t *testing.T) {
	meta := &familyMetadataFixture{a: c.NewID(), b: c.NewID(), third: c.NewID(), calculated: c.NewID(), index: c.NewID()}
	f := newPGFamilyFixture(t, func(d *c.Definition) {
		for i, id := range []string{meta.a, meta.b, meta.third} {
			d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: id, Name: []string{"数值甲", "数值乙", "数值丙"}[i],
				DataType: "decimal", Precision: 6, Scale: 2, Nullable: true})
		}
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: meta.calculated, Name: "计算金额",
			DataType: "decimal", Precision: 12, Scale: 2, Nullable: true, ReadOnly: true,
			Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{
				Op: "add", Args: []c.CalculationField{{FieldID: meta.a}, {FieldID: meta.b}}}}})
		d.Schema.Indexes = []c.Index{{ID: meta.index, Name: "原编码索引", FieldIDs: []string{testFieldCode}}}
	})
	meta.subtypeFixture = f
	var ops []c.TransactionOperation
	for i, child := range f.children {
		op := transactionCreate(child.Definition.ID, fmt.Sprintf("meta-%d", i), fmt.Sprintf("实例%d", i))
		op.Values[meta.a], op.Values[meta.b], op.Values[meta.third] = raw("2.00"), raw("3.00"), raw("7.00")
		ops = append(ops, op)
	}
	pgFamilyCopySeed(t, f, ops...)
	query := c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true,
		Select: []string{testFieldCode, meta.calculated}, Page: c.Page{Limit: 1}}
	first := f.query(t, query, 200)
	if !first.HasMore || first.NextCursor == "" {
		t.Fatal("expected a cursor before metadata publication")
	}
	original := f.queryPages(t, query, len(ops))
	for _, row := range original {
		if row.ETag == "" || string(row.Values[meta.calculated]) != `"5.00"` {
			t.Fatal("expected the original row ETag and formula")
		}
	}
	m := meta.manifest(t)
	before := pgFamilyCopySnapshot(t, f, m, false)
	pgFamilyCopyStep(t, f, m, "preview", "preview")
	pgFamilyCopyUnchanged(t, f, m, before)
	pgFamilyCopyPublish(t, f, m, before)

	query.Page.Cursor = first.NextCursor
	f.query(t, query, 422)
	query.Page = c.Page{Limit: 10}
	query.Select[0] = "设备编码"
	f.query(t, query, 422)
	query.Select[0] = "新编码名称"
	for i, row := range f.queryPages(t, query, len(ops)) {
		old := original[i]
		if row.ID != old.ID || row.SchemaID != old.SchemaID || row.ETag != old.ETag {
			t.Fatalf("metadata publication changed row identity or ETag on subtype %s", row.SchemaID)
		}
		if string(row.Values[testFieldCode]) != string(old.Values[testFieldCode]) || string(row.Values[meta.calculated]) != `"9.00"` {
			t.Fatalf("renamed field or new formula is missing on subtype %s", row.SchemaID)
		}
	}
	f.decisions[f.children[2].Definition.ID+":instance.query"] = c.Decision{Allow: true,
		ReadFields: []string{testFieldCode, meta.calculated, meta.a, meta.b}, State: "new-input-denied"}
	f.query(t, query, 403)
}
