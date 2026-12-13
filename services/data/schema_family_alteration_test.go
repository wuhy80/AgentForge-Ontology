package data

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func familyAlterationManifest(t *testing.T, f *subtypeFixture, mutate func(*c.Definition)) c.SchemaFamilyMigration {
	return familyChangeManifest(t, f, c.SchemaFamilyAlterationV1, mutate)
}

func familyChangeManifest(t *testing.T, f *subtypeFixture, kind string, mutate func(*c.Definition)) c.SchemaFamilyMigration {
	t.Helper()
	nextRoot := cloneMigrationDefinition(f.root.Definition)
	mutate(&nextRoot)
	m := c.SchemaFamilyMigration{OperationID: c.NewID(), RootID: f.root.Definition.ID, ChangeKind: kind}
	copies := c.SchemaFamilyCopies(f.root.Definition, nextRoot)
	nextByID := map[string]c.Definition{nextRoot.ID: nextRoot}
	for _, previous := range append([]c.CurrentDefinition{f.root}, f.children...) {
		next := nextRoot
		if previous.Definition.ID != m.RootID {
			local := cloneMigrationDefinition(previous.Definition)
			local.Schema.InheritedDroppedFields = nil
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
		member := c.SchemaFamilyMigrationMember{OperationID: c.NewID(), Previous: previous, Definition: next, Digest: digest(next)}
		if kind == c.SchemaFamilyCopyV1 {
			member.Copies = append([]c.SchemaFamilyCopy(nil), copies...)
		}
		m.Members = append(m.Members, member)
	}
	m.ManifestDigest = c.SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
	if err := c.ValidateSchemaFamilyMigration(m); err != nil {
		t.Fatal(err)
	}
	return orderedFamily(m)
}

func widenFamilyPrice(d *c.Definition) { d.Schema.Properties[1].Precision = 30 }

func TestSchemaFamilyAlterationPlannerIsExplicit(t *testing.T) {
	old := testDefinition()
	old.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "索引", FieldIDs: []string{testFieldCode}}}
	next := cloneMigrationDefinition(old)
	next.Schema.Properties[0].DataType = "text"
	next.Schema.Properties[1].Precision = 30
	next.Schema.Indexes[0].FieldIDs = []string{testFieldDept}
	plan, statements, err := schemaFamilyPlanner(c.SchemaFamilyAlterationV1)(old, next)
	if err != nil || len(statements) != 2 || !plan.refreshETags || !strings.Contains(plan.alterStatement, "DROP INDEX") || !strings.Contains(plan.alterStatement, "MODIFY COLUMN") {
		t.Fatalf("missing atomic alteration: %+v %v", statements, err)
	}
	for _, kind := range []string{"", c.SchemaFamilyMetadataV1, "unknown"} {
		if _, _, err := schemaFamilyPlanner(kind)(old, next); err == nil {
			t.Fatalf("kind %q accepted alteration", kind)
		}
	}
	old.Schema.BaseSchemaRef, next.Schema.BaseSchemaRef = &c.SchemaReference{ID: c.NewID()}, &c.SchemaReference{ID: c.NewID()}
	if _, _, err := planPlatformMigration(old, next); err == nil {
		t.Fatal("ordinary planner lost inheritance guard")
	}
}

func TestMySQLSchemaFamilyAlterationValuesAndETagRecovery(t *testing.T) {
	index := c.NewID()
	f := newSubtypeFixture(t, func(d *c.Definition) {
		d.Schema.Indexes = []c.Index{{ID: index, Name: "编码索引", FieldIDs: []string{testFieldCode}}}
	})
	const text = "电机⚙️中文与UTF8"
	const price = "9007199254740993.001"
	for i, child := range f.children {
		op := transactionCreate(child.Definition.ID, string(rune('a'+i)), text)
		op.Values[testFieldPrice] = raw(price)
		f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{op}}, false, 200)
	}
	metadata := &familyMetadataFixture{subtypeFixture: f}
	before := metadata.physicalState(t)
	m := familyAlterationManifest(t, f, func(d *c.Definition) {
		d.Schema.Properties[0].DataType = "text"
		widenFamilyPrice(d)
		d.Schema.Indexes[0].FieldIDs = []string{testFieldDept}
	})
	w := familyTestCall(t, f, "/internal/schema-families/preview", m)
	familyTestExpect(t, w, 200)
	preview := mutationDecode[c.SchemaFamilyMigrationResult](t, w)
	for _, entry := range preview.Members {
		if len(entry.Statements) != 2 || !strings.Contains(entry.Statements[0], "DROP INDEX") {
			t.Fatal("family preview omitted atomic alter and ETag refresh")
		}
	}
	if !reflect.DeepEqual(before, metadata.physicalState(t)) {
		t.Fatal("alteration preview mutated storage")
	}
	// Stop after this member's atomic ALTER, before its ETag transaction.
	failID := f.children[2].Definition.ID
	trigger := physical("test_family_alter_", c.NewID())
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE UPDATE ON " + quote(tableName(failID)) + " FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected ETag refresh failure'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 503)
	for _, item := range m.Members {
		if item.Definition.ID == failID {
			if err := verifyTable(context.Background(), f.engine.DB(), item.Definition); err != nil {
				t.Fatal("atomic ALTER did not complete before injected failure", err)
			}
		}
	}
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	receiptTrigger := physical("test_family_alter_receipt_", c.NewID())
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(receiptTrigger) + " BEFORE UPDATE ON af_data_schema_migrations FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + failID + "' AND NEW.status='prepared' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected prepare receipt failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(receiptTrigger)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 503)
	refreshed := metadata.physicalState(t)
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(receiptTrigger)); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	familyTestStatus(t, f, m, "prepared")
	prepared := metadata.physicalState(t)
	for key, value := range refreshed {
		if strings.HasPrefix(key, failID+":row:") && prepared[key] != value {
			t.Fatal("prepare receipt recovery refreshed the completed ETag twice")
		}
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	if !reflect.DeepEqual(prepared, metadata.physicalState(t)) {
		t.Fatal("prepared replay refreshed ETags twice")
	}
	familyTestSetCurrent(f, m)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	after := metadata.physicalState(t)
	for key, value := range before {
		if strings.Contains(key, ":row:") && after[key] == value {
			t.Fatal("widening did not rotate a concrete row ETag")
		}
	}
	if after["af_data_record_history"] != before["af_data_record_history"] || after["af_data_outbox"] != before["af_data_outbox"] || !reflect.DeepEqual(prepared, after) {
		t.Fatal("alteration/replay generated business events or changed prepared rows")
	}
	q := c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true, Select: []string{testFieldCode, testFieldPrice}, Page: c.Page{Limit: 10}}
	rows := f.query(t, q, 200)
	if len(rows.Data) != 3 {
		t.Fatal("alteration lost concrete instances")
	}
	for _, row := range rows.Data {
		if string(row.Values[testFieldCode]) != string(raw(text)) || string(row.Values[testFieldPrice]) != string(raw(price)) {
			t.Fatal("alteration changed UTF8 or exact decimal values")
		}
	}
}

func TestMySQLSchemaFamilyIndexOnlyAndGrandchildUniquePreflight(t *testing.T) {
	f := newSubtypeFixture(t, func(d *c.Definition) {
		d.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "编码唯一", Unique: true, FieldIDs: []string{testFieldCode}}}
	})
	grandchild := f.children[2]
	f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(grandchild.Definition.ID, "one", "A"), transactionCreate(grandchild.Definition.ID, "two", "B")}}, false, 200)
	m := familyAlterationManifest(t, f, func(d *c.Definition) { d.Schema.Indexes[0].FieldIDs = []string{testFieldDept} })
	w := familyTestCall(t, f, "/internal/schema-families/prepare", m)
	familyTestExpect(t, w, 422)
	if !strings.Contains(w.Body.String(), "schema_family_rejected") {
		t.Fatal("grandchild-only duplicate was not safely rejected")
	}
	familyTestStatus(t, f, m, "ready")
	if _, err := f.engine.DB().Exec("UPDATE " + quote(tableName(grandchild.Definition.ID)) + " SET " + quote(columnName(testFieldDept)) + "=" + quote(columnName(testFieldCode))); err != nil {
		t.Fatal(err)
	}
	metadata := &familyMetadataFixture{subtypeFixture: f}
	before := metadata.physicalState(t)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	familyTestSetCurrent(f, m)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	after := metadata.physicalState(t)
	for key, value := range before {
		if strings.Contains(key, ":row:") && after[key] != value {
			t.Fatal("index-only update rotated a row ETag")
		}
	}
}

func familyInsertSavedQuery(t *testing.T, f *subtypeFixture, q c.QuerySpec, count int) {
	t.Helper()
	for i := 0; i < count; i++ {
		id := c.NewID()
		input := c.SavedQueryInput{Name: id, Source: c.SavedQuerySource{Kind: "visual"}, Query: q}
		_, err := f.engine.DB().Exec(`INSERT INTO af_data_saved_queries (tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at) VALUES (?,?,?,?,?,?,?,NOW(),NOW())`, f.p.TenantID, "hidden-owner", id, id, nameKey(id), string(mustMutationJSON(t, input)), digest(input))
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestMySQLSchemaFamilyAlterationReferencesAndSharedBudget(t *testing.T) {
	f := newSubtypeFixture(t)
	m := familyAlterationManifest(t, f, widenFamilyPrice)
	grandchild := f.children[2]
	checkBlocked := func() {
		t.Helper()
		familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", m), 422)
		w := familyTestCall(t, f, "/internal/schema-families/prepare", m)
		familyTestExpect(t, w, 422)
		if !strings.Contains(w.Body.String(), "schema_family_rejected") {
			t.Fatal("reference check did not safely reject before closing gates")
		}
		familyTestStatus(t, f, m, "ready")
	}
	familyInsertSavedQuery(t, f, c.QuerySpec{From: c.Source{SchemaID: grandchild.Definition.ID}, Select: []string{testFieldPrice}}, 1)
	checkBlocked()
	if _, err := f.engine.DB().Exec("DELETE FROM af_data_saved_queries WHERE tenant_id=?", f.p.TenantID); err != nil {
		t.Fatal(err)
	}
	// No individual scan exceeds 200, but 51 templates repeated for 4
	// affected members exceed the shared family budget and must not pass.
	familyInsertSavedQuery(t, f, c.QuerySpec{From: c.Source{SchemaID: grandchild.Definition.ID}, Select: []string{testFieldCode}}, 51)
	checkBlocked()
	if _, err := f.engine.DB().Exec("DELETE FROM af_data_saved_queries WHERE tenant_id=? LIMIT 1", f.p.TenantID); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", m), 200)
	if _, err := f.engine.DB().Exec("UPDATE af_data_saved_queries SET template_json='{}' WHERE tenant_id=? LIMIT 1", f.p.TenantID); err != nil {
		t.Fatal(err)
	}
	// Invalid plans cannot certify that the affected field is absent.
	checkBlocked()
	if _, err := f.engine.DB().Exec("DELETE FROM af_data_saved_queries WHERE tenant_id=?", f.p.TenantID); err != nil {
		t.Fatal(err)
	}
	job := c.NewID()
	chunk := [][]c.TransactionOperation{{{SchemaID: grandchild.Definition.ID, SchemaETag: grandchild.ETag, Operation: "create", Values: map[string]json.RawMessage{testFieldPrice: raw("1.000")}}}}
	_, err := f.engine.DB().Exec(`INSERT INTO af_data_csv_imports(tenant_id,subject_id,id,schema_id,schema_etag,request_hash,fingerprint,status,next_chunk,total_chunks,chunk_data,expires_at) VALUES (?,'hidden-owner',?,?,?,'','','paused',0,1,?,UTC_TIMESTAMP()+INTERVAL 1 DAY)`, f.p.TenantID, job, grandchild.Definition.ID, grandchild.ETag, mustMutationJSON(t, chunk))
	if err != nil {
		t.Fatal(err)
	}
	checkBlocked()
	if _, err := f.engine.DB().Exec("UPDATE af_data_csv_imports SET chunk_data='broken' WHERE tenant_id=? AND id=?", f.p.TenantID, job); err != nil {
		t.Fatal(err)
	}
	checkBlocked()
	if _, err := f.engine.DB().Exec("DELETE FROM af_data_csv_imports WHERE tenant_id=?", f.p.TenantID); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
}

func TestMySQLSchemaFamilyAlterationLocalFormulaBlocks(t *testing.T) {
	f := newSubtypeFixture(t)
	grandchild := cloneMigrationDefinition(f.children[2].Definition)
	grandchild.Schema.Properties = append(grandchild.Schema.Properties, c.Property{ID: c.NewID(), Name: "后代局部计算", DataType: "decimal", Precision: 30, Scale: 3, Nullable: true, ReadOnly: true, Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add", Args: []c.CalculationField{{FieldID: testFieldPrice}, {FieldID: testFieldPrice}}}}})
	previous := f.children[2]
	operation := c.NewID()
	familyTestExpect(t, familyTestCall(t, f, "/internal/publications/prepare", c.PrepareRequest{OperationID: operation, Definition: grandchild, PreviousDigest: previous.ETag, Digest: digest(grandchild)}), 200)
	current := c.CurrentDefinition{Definition: grandchild, ETag: digest(grandchild), Status: "active"}
	f.defs[grandchild.ID] = current
	familyTestExpect(t, familyTestCall(t, f, "/internal/publications/activate", c.ActivateRequest{OperationID: operation, DefinitionID: grandchild.ID, Digest: current.ETag}), 200)
	f.children[2] = current
	m := familyAlterationManifest(t, f, widenFamilyPrice)
	w := familyTestCall(t, f, "/internal/schema-families/prepare", m)
	familyTestExpect(t, w, 422)
	if !strings.Contains(w.Body.String(), "schema_family_rejected") {
		t.Fatal("grandchild local formula was not safely blocked")
	}
	familyTestStatus(t, f, m, "ready")
}

func TestMySQLSchemaFamilyFulltextAlteration(t *testing.T) {
	first, second := c.NewID(), c.NewID()
	f := newSubtypeFixture(t, func(d *c.Definition) {
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: first, Name: "原正文", DataType: "text", Nullable: true}, c.Property{ID: second, Name: "新正文", DataType: "text", Nullable: true})
		d.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "正文全文", Type: "fulltext", FieldIDs: []string{first}}}
	})
	for i, child := range f.children {
		op := transactionCreate(child.Definition.ID, string(rune('a'+i)), string(rune('A'+i)))
		op.Values[first], op.Values[second] = raw("旧正文内容"), raw("新正文知识图谱")
		f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{op}}, false, 200)
	}
	m := familyAlterationManifest(t, f, func(d *c.Definition) {
		for i := range d.Schema.Properties {
			if d.Schema.Properties[i].ID == first {
				d.Schema.Properties[i].DataType = "longtext"
			}
		}
		d.Schema.Indexes[0].FieldIDs = []string{second}
	})
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", m), 200)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	familyTestSetCurrent(f, m)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	// Exercise widening while the field itself remains FULLTEXT-indexed.
	indexed := familyAlterationManifest(t, f, func(d *c.Definition) {
		for i := range d.Schema.Properties {
			if d.Schema.Properties[i].ID == second {
				d.Schema.Properties[i].DataType = "longtext"
			}
		}
	})
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", indexed), 200)
	familyTestSetCurrent(f, indexed)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", indexed), 200)
	for _, child := range f.children {
		var count int
		if err := verifyTable(context.Background(), f.engine.DB(), child.Definition); err != nil {
			t.Fatal(err)
		}
		if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM "+quote(tableName(child.Definition.ID))+" WHERE MATCH("+quote(columnName(second))+") AGAINST (? IN BOOLEAN MODE)", `+"知识图谱"`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("new fulltext binding unavailable: %d %v", count, err)
		}
	}
}

func TestSchemaFamilyAlterationStageInputsBlock(t *testing.T) {
	old := testDefinition()
	old.Schema.Lifecycle = &c.SchemaLifecycle{Stages: []c.LifecycleStage{{ID: c.NewID(), Name: "阶段", ComputeInputs: map[string]string{"amount": testFieldPrice}}}}
	next := cloneMigrationDefinition(old)
	widenFamilyPrice(&next)
	impact := fieldRetirementChanges(old.Schema, next.Schema)
	if len(impact) != 1 || !impact[0].StageCalculation {
		t.Fatal("widening omitted a stage input dependency")
	}
}
