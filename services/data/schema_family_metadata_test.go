package data

import (
	"reflect"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type familyMetadataFixture struct {
	*subtypeFixture
	a, b, third, calculated, index string
}

func newFamilyMetadataFixture(t *testing.T) *familyMetadataFixture {
	t.Helper()
	f := &familyMetadataFixture{a: c.NewID(), b: c.NewID(), third: c.NewID(), calculated: c.NewID(), index: c.NewID()}
	f.subtypeFixture = newSubtypeFixture(t, func(d *c.Definition) {
		for i, id := range []string{f.a, f.b, f.third} {
			d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: id, Name: []string{"数值甲", "数值乙", "数值丙"}[i], DataType: "decimal", Precision: 6, Scale: 2, Nullable: true})
		}
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: f.calculated, Name: "计算金额", DataType: "decimal", Precision: 12, Scale: 2, Nullable: true, ReadOnly: true, Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add", Args: []c.CalculationField{{FieldID: f.a}, {FieldID: f.b}}}}})
		d.Schema.Indexes = []c.Index{{ID: f.index, Name: "原编码索引", FieldIDs: []string{testFieldCode}}}
	})
	var ops []c.TransactionOperation
	for i, child := range f.children {
		op := transactionCreate(child.Definition.ID, string(rune('a'+i)), string(rune('A'+i)))
		op.Values[f.a], op.Values[f.b], op.Values[f.third] = raw("2.00"), raw("3.00"), raw("7.00")
		ops = append(ops, op)
	}
	f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: ops}, false, 200)
	return f
}

func (f *familyMetadataFixture) manifest(t *testing.T) c.SchemaFamilyMigration {
	t.Helper()
	nextRoot := cloneMigrationDefinition(f.root.Definition)
	nextRoot.Schema.Properties[0].Name = "新编码名称"
	nextRoot.Schema.Indexes[0].Name = "新编码索引"
	for i := range nextRoot.Schema.Properties {
		if nextRoot.Schema.Properties[i].ID == f.calculated {
			nextRoot.Schema.Properties[i].Calculation.Expression.Args[1].FieldID = f.third
		}
	}
	m := c.SchemaFamilyMigration{OperationID: c.NewID(), RootID: f.root.Definition.ID, ChangeKind: c.SchemaFamilyMetadataV1}
	nextByID := map[string]c.Definition{nextRoot.ID: nextRoot}
	for _, previous := range append([]c.CurrentDefinition{f.root}, f.children...) {
		next := nextRoot
		if previous.Definition.ID != m.RootID {
			local := cloneMigrationDefinition(previous.Definition)
			local.Schema.Properties, local.Schema.Indexes = nil, nil
			for _, field := range previous.Definition.Schema.Properties {
				if field.InheritedFrom == "" {
					local.Schema.Properties = append(local.Schema.Properties, field)
				}
			}
			for _, index := range previous.Definition.Schema.Indexes {
				if index.InheritedFrom == "" {
					local.Schema.Indexes = append(local.Schema.Indexes, index)
				}
			}
			parent := nextByID[local.Schema.BaseSchemaRef.ID]
			var err error
			next, err = c.CompileSchemaInheritance(local, &parent)
			if err != nil {
				t.Fatal(err)
			}
		}
		nextByID[next.ID] = next
		m.Members = append(m.Members, c.SchemaFamilyMigrationMember{OperationID: c.NewID(), Previous: previous, Definition: next, Digest: digest(next)})
	}
	m.ManifestDigest = c.SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
	if err := c.ValidateSchemaFamilyMigration(m); err != nil {
		t.Fatal(err)
	}
	return orderedFamily(m)
}

func TestSchemaFamilyMetadataPlannerRejectsOtherKindsAndShapes(t *testing.T) {
	old := testDefinition()
	next := cloneMigrationDefinition(old)
	next.Schema.Properties[0].Name = "新名称"
	plan, statements, err := schemaFamilyPlanner(c.SchemaFamilyMetadataV1)(old, next)
	if err != nil || len(statements) != 0 || plan.refreshETags || plan.alterStatement != "" || len(plan.Properties)+len(plan.Indexes) != 0 {
		t.Fatalf("metadata plan must have no physical work: %+v %v", plan, err)
	}
	if _, _, err = schemaFamilyPlanner("")(old, next); err == nil {
		t.Fatal("legacy addition silently accepted metadata update")
	}
	if _, _, err = schemaFamilyPlanner("future-kind")(old, next); err == nil {
		t.Fatal("unknown kind was guessed")
	}
	next.Schema.Properties[0].Nullable = !old.Schema.Properties[0].Nullable
	if _, _, err = schemaFamilyPlanner(c.SchemaFamilyMetadataV1)(old, next); err == nil {
		t.Fatal("metadata update changed a storage constraint")
	}
}

func (f *familyMetadataFixture) physicalState(t *testing.T) map[string]string {
	t.Helper()
	state := map[string]string{}
	for _, current := range append([]c.CurrentDefinition{f.root}, f.children...) {
		var table, statement string
		if err := f.engine.DB().QueryRow("SHOW CREATE TABLE "+quote(tableName(current.Definition.ID))).Scan(&table, &statement); err != nil {
			t.Fatal(err)
		}
		state[current.Definition.ID+":ddl"] = statement
		rows, err := f.engine.DB().Query("SELECT id,etag FROM "+quote(tableName(current.Definition.ID))+" WHERE tenant_id=? ORDER BY id", f.p.TenantID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, etag string
			if err := rows.Scan(&id, &etag); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			state[current.Definition.ID+":row:"+id] = etag
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
	}
	for _, table := range []string{"af_data_record_history", "af_data_outbox"} {
		var count string
		if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM "+table+" WHERE tenant_id=?", f.p.TenantID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		state[table] = count
	}
	return state
}

func TestMySQLSchemaFamilyMetadataNoPhysicalChangesAndCurrentFormula(t *testing.T) {
	f := newFamilyMetadataFixture(t)
	query := c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true, Select: []string{testFieldCode, f.calculated}, OrderBy: []c.Order{{Field: f.calculated, Direction: "asc"}}, Page: c.Page{Limit: 1}}
	before := f.query(t, query, 200)
	if !before.HasMore || string(before.Data[0].Values[f.calculated]) != `"5.00"` {
		t.Fatal("old formula fixture failed")
	}
	state := f.physicalState(t)
	// Any attempted row mutation is an actual test failure, even if it would
	// otherwise restore the same value. These triggers remain during recovery.
	for _, current := range f.children {
		trigger := physical("test_meta_no_update_", current.Definition.ID)
		if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE UPDATE ON " + quote(tableName(current.Definition.ID)) + " FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='metadata must not update records'"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	}
	m := f.manifest(t)
	w := familyTestCall(t, f.subtypeFixture, "/internal/schema-families/preview", m)
	familyTestExpect(t, w, 200)
	preview := mutationDecode[c.SchemaFamilyMigrationResult](t, w)
	for _, member := range preview.Members {
		if len(member.Statements) != 0 || member.Status != "preview" {
			t.Fatal("metadata preview contains physical statements")
		}
	}
	for retry := 0; retry < 2; retry++ {
		familyTestExpect(t, familyTestCall(t, f.subtypeFixture, "/internal/schema-families/prepare", m), 200)
	}
	familyTestStatus(t, f.subtypeFixture, m, "prepared")
	if !reflect.DeepEqual(state, f.physicalState(t)) {
		t.Fatal("metadata preparation changed storage/rows/history/outbox")
	}
	familyTestSetCurrent(f.subtypeFixture, m)
	for retry := 0; retry < 2; retry++ {
		familyTestExpect(t, familyTestCall(t, f.subtypeFixture, "/internal/schema-families/activate", m), 200)
		familyTestExpect(t, familyTestCall(t, f.subtypeFixture, "/internal/schema-families/prepare", m), 200)
	}
	if !reflect.DeepEqual(state, f.physicalState(t)) {
		t.Fatal("metadata activation/replay changed storage/rows/history/outbox")
	}
	query.Page.Cursor = before.NextCursor
	f.query(t, query, 422)
	query.Page = c.Page{Limit: 10}
	after := f.query(t, query, 200)
	if len(after.Data) != len(f.children) {
		t.Fatal("metadata update changed subtype instances")
	}
	for _, instance := range after.Data {
		if string(instance.Values[f.calculated]) != `"9.00"` {
			t.Fatal("current virtual formula was not used by a concrete subtype")
		}
	}
	f.decisions[f.children[2].Definition.ID+":instance.query"] = c.Decision{Allow: true, ReadFields: []string{testFieldCode, f.calculated, f.a, f.b}, State: "new-input-denied"}
	f.query(t, query, 403)
}

func TestMySQLSchemaFamilyMetadataReceiptAndActivationRecovery(t *testing.T) {
	f := newFamilyMetadataFixture(t)
	state := f.physicalState(t)
	m := f.manifest(t)
	trigger := physical("test_meta_receipt_", c.NewID())
	_, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE UPDATE ON af_data_schema_migrations FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + m.Members[1].Definition.ID + "' AND NEW.status='prepared' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected metadata receipt failure'; END IF; END")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	familyTestExpect(t, familyTestCall(t, f.subtypeFixture, "/internal/schema-families/prepare", m), 503)
	if !reflect.DeepEqual(state, f.physicalState(t)) {
		t.Fatal("failed metadata prepare changed records")
	}
	if _, err = f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f.subtypeFixture, "/internal/schema-families/prepare", m), 200)
	// This represents Metadata failing to commit its entire family (for
	// example its audit transaction); Data must keep all gates prepared.
	familyTestExpect(t, familyTestCall(t, f.subtypeFixture, "/internal/schema-families/activate", m), 409)
	familyTestStatus(t, f.subtypeFixture, m, "prepared")
	familyTestSetCurrent(f.subtypeFixture, m)
	activationTrigger := physical("test_meta_activate_", c.NewID())
	_, err = f.engine.DB().Exec("CREATE TRIGGER " + quote(activationTrigger) + " BEFORE UPDATE ON af_data_gates FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + m.Members[len(m.Members)-1].Definition.ID + "' AND NEW.status='ready' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected metadata activation failure'; END IF; END")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(activationTrigger)) })
	familyTestExpect(t, familyTestCall(t, f.subtypeFixture, "/internal/schema-families/activate", m), 500)
	familyTestStatus(t, f.subtypeFixture, m, "prepared")
	if _, err = f.engine.DB().Exec("DROP TRIGGER " + quote(activationTrigger)); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f.subtypeFixture, "/internal/schema-families/activate", m), 200)
	familyTestExpect(t, familyTestCall(t, f.subtypeFixture, "/internal/schema-families/activate", m), 200)
	if !reflect.DeepEqual(state, f.physicalState(t)) {
		t.Fatal("metadata recovery changed storage/rows/history/outbox")
	}
}

func TestMySQLSchemaFamilyMetadataRejectsDriftAndWrongKind(t *testing.T) {
	f := newFamilyMetadataFixture(t)
	m := f.manifest(t)
	wrong := m
	wrong.ChangeKind = ""
	wrong.ManifestDigest = c.SchemaFamilyManifestDigest(wrong.RootID, wrong.Members)
	familyTestExpect(t, familyTestCall(t, f.subtypeFixture, "/internal/schema-families/prepare", wrong), 422)
	wrong.ChangeKind = "unsupported"
	wrong.ManifestDigest = c.SchemaFamilyManifestDigest(wrong.RootID, wrong.Members, wrong.ChangeKind)
	familyTestExpect(t, familyTestCall(t, f.subtypeFixture, "/internal/schema-families/prepare", wrong), 422)
	familyTestStatus(t, f.subtypeFixture, m, "ready")
	if _, err := f.engine.DB().Exec("ALTER TABLE " + quote(tableName(m.Members[1].Definition.ID)) + " ADD COLUMN unexpected INT NULL"); err != nil {
		t.Fatal(err)
	}
	w := familyTestCall(t, f.subtypeFixture, "/internal/schema-families/prepare", m)
	familyTestExpect(t, w, 422)
	if !strings.Contains(w.Body.String(), "schema_family_rejected") {
		t.Fatal("physical drift was not safely rejected before closure")
	}
	familyTestStatus(t, f.subtypeFixture, m, "ready")
}

func TestSchemaFamilyMetadataPlannerRejectsInexactChangedOperands(t *testing.T) {
	old := testDefinition()
	a, b, result := c.NewID(), c.NewID(), c.NewID()
	old.Schema.Properties = append(old.Schema.Properties, c.Property{ID: a, Name: "甲", DataType: "decimal", Precision: 4, Scale: 2, Nullable: true}, c.Property{ID: b, Name: "乙", DataType: "decimal", Precision: 4, Scale: 2, Nullable: true}, c.Property{ID: result, Name: "结果", DataType: "decimal", Precision: 7, Scale: 2, Nullable: true, ReadOnly: true, Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add", Args: []c.CalculationField{{FieldID: a}, {FieldID: b}}}}})
	next := cloneMigrationDefinition(old)
	next.Schema.Properties[len(next.Schema.Properties)-1].Calculation.Expression.Args[1].FieldID = testFieldPrice
	_, _, err := schemaFamilyPlanner(c.SchemaFamilyMetadataV1)(old, next)
	if err == nil {
		t.Fatal("changed formula operands exceeded the declared result domain")
	}
}
