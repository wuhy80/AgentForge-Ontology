package data

import (
	"bytes"
	"context"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func familyRetireField(d *c.Definition, field string) {
	for i := range d.Schema.Properties {
		if d.Schema.Properties[i].ID == field {
			d.Schema.Properties[i].Deprecated = true
		}
	}
}

func familyRemoveField(d *c.Definition, field string) {
	fields := d.Schema.Properties[:0]
	for _, p := range d.Schema.Properties {
		if p.ID != field {
			fields = append(fields, p)
		}
	}
	d.Schema.Properties = fields
	d.Schema.DroppedFieldIDs = append(d.Schema.DroppedFieldIDs, field)
}

func familyCompleteChange(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration) {
	t.Helper()
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	familyTestSetCurrent(f, m)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
}

func newFamilyRemovalFixture(t *testing.T) (*subtypeFixture, string) {
	t.Helper()
	field := c.NewID()
	f := newSubtypeFixture(t, func(d *c.Definition) {
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: field, Name: "将退役说明", DataType: "string", Nullable: true})
	})
	return f, field
}

func familyPublicRequest(t *testing.T, f *subtypeFixture, method, schema, suffix string, body any, headers map[string]string, expected int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "/data/schemas/"+schema+suffix, bytes.NewReader(mustMutationJSON(t, body)))
	r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
	for key, value := range headers {
		r.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	familyTestExpect(t, w, expected)
	return w
}

func TestSchemaFamilyRetirementAndRemovalPlans(t *testing.T) {
	old := testDefinition()
	retired := cloneMigrationDefinition(old)
	familyRetireField(&retired, testFieldPrice)
	plan, statements, err := schemaFamilyPlanner(c.SchemaFamilyRetirementV1)(old, retired)
	if err != nil || plan.refreshETags || plan.alterStatement != "" || len(statements) != 0 {
		t.Fatalf("retirement must be metadata-only: %+v %v", statements, err)
	}
	removed := cloneMigrationDefinition(retired)
	familyRemoveField(&removed, testFieldPrice)
	plan, statements, err = schemaFamilyPlanner(c.SchemaFamilyRemovalV1)(retired, removed)
	if err != nil || !plan.refreshETags || len(statements) != 2 || !strings.Contains(statements[0], "DROP COLUMN") {
		t.Fatalf("missing physical removal plan: %+v %v", statements, err)
	}
	if _, _, err = schemaFamilyPlanner(c.SchemaFamilyRemovalV1)(old, removed); err == nil {
		t.Fatal("retirement and removal were accepted in one operation")
	}
	for _, kind := range []string{"", c.SchemaFamilyMetadataV1, c.SchemaFamilyAlterationV1} {
		if _, _, err := schemaFamilyPlanner(kind)(retired, removed); err == nil {
			t.Fatalf("old kind %q accepted removal", kind)
		}
	}
	derived := cloneMigrationDefinition(removed)
	ancestor, tombstone := c.NewID(), c.NewID()
	derived.Schema.BaseSchemaRef = &c.SchemaReference{ID: ancestor}
	derived.Schema.AncestorIDs = []string{ancestor}
	before := storageSignature(derived)
	derived.Schema.InheritedDroppedFields = []c.InheritedDroppedField{{FieldID: tombstone, InheritedFrom: ancestor}}
	if storageSignature(derived) != before || validateInheritanceRuntime(derived) != nil {
		t.Fatal("pure derived tombstone changed physical signature or was rejected")
	}
	derived.Schema.InheritedDroppedFields[0].FieldID = testFieldCode
	if validateInheritanceRuntime(derived) == nil {
		t.Fatal("runtime accepted a live tombstoned ID")
	}
}

func TestMySQLSchemaFamilyRetirementRemovalAndRecovery(t *testing.T) {
	f, field := newFamilyRemovalFixture(t)
	for i, child := range f.children {
		op := transactionCreate(child.Definition.ID, string(rune('a'+i)), "保留中文⚙️")
		op.Values[testFieldPrice], op.Values[field] = raw("9007199254740993.001"), raw("旧值仍在")
		f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{op}}, false, 200)
	}
	metadata := &familyMetadataFixture{subtypeFixture: f}
	before := metadata.physicalState(t)
	triggers := []string{}
	for _, child := range f.children {
		trigger := physical("test_retire_no_update_", child.Definition.ID)
		if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE UPDATE ON " + quote(tableName(child.Definition.ID)) + " FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='retirement cannot update records'"); err != nil {
			t.Fatal(err)
		}
		triggers = append(triggers, trigger)
		t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	}
	retirement := familyChangeManifest(t, f, c.SchemaFamilyRetirementV1, func(d *c.Definition) { familyRetireField(d, field) })
	w := familyTestCall(t, f, "/internal/schema-families/preview", retirement)
	familyTestExpect(t, w, 200)
	for _, member := range mutationDecode[c.SchemaFamilyMigrationResult](t, w).Members {
		if len(member.Statements) != 0 {
			t.Fatal("retirement preview contains physical work")
		}
	}
	retireReceipt := physical("test_retire_receipt_", c.NewID())
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(retireReceipt) + " BEFORE UPDATE ON af_data_schema_migrations FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + retirement.Members[1].Definition.ID + "' AND NEW.status='prepared' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected retirement receipt failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(retireReceipt)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", retirement), 503)
	if !reflect.DeepEqual(before, metadata.physicalState(t)) {
		t.Fatal("failed retirement receipt changed records")
	}
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(retireReceipt)); err != nil {
		t.Fatal(err)
	}
	familyCompleteChange(t, f, retirement)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", retirement), 200)
	if !reflect.DeepEqual(before, metadata.physicalState(t)) {
		t.Fatal("retirement changed table, ETag, history or event count")
	}
	for _, trigger := range triggers {
		if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
			t.Fatal(err)
		}
	}
	for _, child := range f.children {
		var value string
		if err := f.engine.DB().QueryRow("SELECT " + quote(columnName(field)) + " FROM " + quote(tableName(child.Definition.ID)) + " LIMIT 1").Scan(&value); err != nil || value != "旧值仍在" {
			t.Fatal("retirement discarded existing data")
		}
	}
	removal := familyChangeManifest(t, f, c.SchemaFamilyRemovalV1, func(d *c.Definition) { familyRemoveField(d, field) })
	for _, item := range removal.Members {
		if item.Definition.ID == removal.RootID {
			if !slices.Equal(item.Definition.Schema.DroppedFieldIDs, []string{field}) || len(item.Definition.Schema.InheritedDroppedFields) != 0 {
				t.Fatal("root removal did not retain a local tombstone")
			}
		} else if !reflect.DeepEqual(item.Definition.Schema.InheritedDroppedFields, []c.InheritedDroppedField{{FieldID: field, InheritedFrom: removal.RootID}}) || len(item.Definition.Schema.DroppedFieldIDs) != 0 {
			t.Fatal("derived removal lost original declaring identity")
		}
	}
	failID := f.children[2].Definition.ID
	trigger := physical("test_remove_after_ddl_", c.NewID())
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE UPDATE ON " + quote(tableName(failID)) + " FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected removal ETag failure'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", removal), 503)
	for _, item := range removal.Members {
		if item.Definition.ID == failID {
			if err := verifyTable(context.Background(), f.engine.DB(), item.Definition); err != nil {
				t.Fatal("DROP was not atomically complete before ETag failure", err)
			}
		}
	}
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	removeReceipt := physical("test_remove_receipt_", c.NewID())
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(removeReceipt) + " BEFORE UPDATE ON af_data_schema_migrations FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + failID + "' AND NEW.status='prepared' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected removal receipt failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(removeReceipt)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", removal), 503)
	refreshed := metadata.physicalState(t)
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(removeReceipt)); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", removal), 200)
	prepared := metadata.physicalState(t)
	for key, value := range refreshed {
		if strings.HasPrefix(key, failID+":row:") && prepared[key] != value {
			t.Fatal("removal receipt replay refreshed a committed ETag twice")
		}
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", removal), 200)
	if !reflect.DeepEqual(prepared, metadata.physicalState(t)) {
		t.Fatal("removal replay refreshed ETags twice")
	}
	// Metadata not committing (including an audit rollback) cannot open any
	// member. Actual cross-service audit failure is tested by the coordinator.
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", removal), 409)
	familyTestStatus(t, f, removal, "prepared")
	familyTestSetCurrent(f, removal)
	activationTrigger := physical("test_remove_activate_", c.NewID())
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(activationTrigger) + " BEFORE UPDATE ON af_data_gates FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + removal.Members[len(removal.Members)-1].Definition.ID + "' AND NEW.status='ready' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected removal activation failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(activationTrigger)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", removal), 500)
	familyTestStatus(t, f, removal, "prepared")
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(activationTrigger)); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", removal), 200)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", removal), 200)
	after := metadata.physicalState(t)
	if before["af_data_record_history"] != after["af_data_record_history"] || before["af_data_outbox"] != after["af_data_outbox"] {
		t.Fatal("removal emitted business history or events")
	}
	for key, value := range before {
		if strings.Contains(key, ":row:") && after[key] == value {
			t.Fatal("removal failed to refresh a concrete row ETag")
		}
	}
	rows := f.query(t, c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true, Select: []string{testFieldCode, testFieldPrice}, Page: c.Page{Limit: 10}}, 200)
	if len(rows.Data) != 3 {
		t.Fatal("removal lost records")
	}
	for _, row := range rows.Data {
		if string(row.Values[testFieldCode]) != string(raw("保留中文⚙️")) || string(row.Values[testFieldPrice]) != string(raw("9007199254740993.001")) {
			t.Fatal("removal changed remaining UTF8 or exact decimal")
		}
	}
	// First publication may inherit authoritative tombstones; it must not
	// treat them as this new child's local physical DROP request.
	parent := f.children[0].Definition
	child := cloneMigrationDefinition(parent)
	child.ID, child.Name = c.NewID(), "删除后新子类"
	child.Schema.BaseSchemaRef = &c.SchemaReference{ID: parent.ID}
	child.Schema.AncestorIDs, child.Schema.InheritedDroppedFields = nil, nil
	child.Schema.Properties, child.Schema.Indexes, child.Schema.DroppedFieldIDs = nil, nil, nil
	compiled, err := c.CompileSchemaInheritance(child, &parent)
	if err != nil {
		t.Fatal(err)
	}
	f.publishSubtype(t, compiled)
	if !slices.Equal(c.EffectiveDroppedFieldIDs(compiled.Schema), []string{field}) {
		t.Fatal("new child lost inherited tombstone")
	}
	reused := cloneMigrationDefinition(compiled)
	reused.Schema.Properties = append(reused.Schema.Properties, c.Property{ID: field, Name: "非法复用", DataType: "string", Nullable: true})
	familyTestExpect(t, familyTestCall(t, f, "/internal/publications/prepare", c.PrepareRequest{OperationID: c.NewID(), Definition: reused, Digest: digest(reused)}), 422)
}

func TestMySQLSchemaFamilyRemovalHistoryDoesNotReviveDroppedField(t *testing.T) {
	f, field := newFamilyRemovalFixture(t)
	schema := f.children[0].Definition.ID
	var ids []string
	var revisions []string
	for i := 0; i < 2; i++ {
		op := transactionCreate(schema, string(rune('a'+i)), string(rune('A'+i)))
		op.Values[field] = raw("历史私有旧字段")
		result := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{op}}, false, 200)
		id := result.Results[0].ID
		ids = append(ids, id)
		page := mutationDecode[c.RecordHistoryPage](t, familyPublicRequest(t, f, "GET", schema, "/instances/"+id+"/history", nil, nil, 200))
		revisions = append(revisions, page.Data[0].ID)
		if i == 1 {
			familyPublicRequest(t, f, "DELETE", schema, "/instances/"+id, nil, map[string]string{"If-Match": strconv.Quote(result.Results[0].ETag)}, 204)
		}
	}
	retirement := familyChangeManifest(t, f, c.SchemaFamilyRetirementV1, func(d *c.Definition) { familyRetireField(d, field) })
	familyCompleteChange(t, f, retirement)
	removal := familyChangeManifest(t, f, c.SchemaFamilyRemovalV1, func(d *c.Definition) { familyRemoveField(d, field) })
	familyCompleteChange(t, f, removal)
	for i, id := range ids {
		path := "/instances/" + id + "/history/" + revisions[i]
		w := familyPublicRequest(t, f, "GET", schema, path, nil, nil, 200)
		if strings.Contains(w.Body.String(), field) || strings.Contains(w.Body.String(), "历史私有旧字段") {
			t.Fatal("dropped field leaked through current history projection")
		}
		detail := mutationDecode[c.RecordHistoryDetail](t, w)
		headers := map[string]string{"If-Match": strconv.Quote(detail.CurrentETag)}
		if i == 1 {
			headers = map[string]string{"If-None-Match": "*"}
		}
		familyPublicRequest(t, f, "POST", schema, path+"/restore", c.RecordHistoryRestoreRequest{IdempotencyKey: c.NewID(), FieldIDs: []string{field}}, headers, 422)
		kept := c.RecordHistoryRestoreRequest{IdempotencyKey: c.NewID(), FieldIDs: []string{testFieldCode, testFieldDept}}
		result := mutationDecode[c.RecordHistoryRestoreResult](t, familyPublicRequest(t, f, "POST", schema, path+"/restore", kept, headers, 200))
		if result.Instance.ID != id || result.Recreated != (i == 1) || result.Instance.Values[field] != nil {
			t.Fatal("history restore revived a dropped field or changed record identity")
		}
	}
	var retained bool
	if err := f.engine.DB().QueryRow("SELECT EXISTS(SELECT 1 FROM af_data_record_history WHERE tenant_id=? AND schema_id=? AND JSON_CONTAINS_PATH(after_json,'one',?))", f.p.TenantID, schema, "$.values.\""+field+"\"").Scan(&retained); err != nil || !retained {
		t.Fatal("fixture did not preserve original history; removal is not history erasure")
	}
	var physical int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=? AND column_name=?", tableName(schema), columnName(field)).Scan(&physical); err != nil || physical != 0 {
		t.Fatal("history recovery recreated a dropped physical column")
	}
}

func TestMySQLSchemaFamilyRetirementRemovalReferencesBlocked(t *testing.T) {
	f, field := newFamilyRemovalFixture(t)
	retirement := familyChangeManifest(t, f, c.SchemaFamilyRetirementV1, func(d *c.Definition) { familyRetireField(d, field) })
	grandchild := f.children[2].Definition.ID
	familyInsertSavedQuery(t, f, c.QuerySpec{From: c.Source{SchemaID: grandchild}, Select: []string{field}}, 1)
	checkBlocked := func(m c.SchemaFamilyMigration) {
		t.Helper()
		w := familyTestCall(t, f, "/internal/schema-families/prepare", m)
		familyTestExpect(t, w, 422)
		if !strings.Contains(w.Body.String(), "schema_family_rejected") {
			t.Fatal("retirement/removal reference was not rejected before closure")
		}
		familyTestStatus(t, f, m, "ready")
	}
	checkBlocked(retirement)
	if _, err := f.engine.DB().Exec("DELETE FROM af_data_saved_queries WHERE tenant_id=?", f.p.TenantID); err != nil {
		t.Fatal(err)
	}
	familyCompleteChange(t, f, retirement)
	removal := familyChangeManifest(t, f, c.SchemaFamilyRemovalV1, func(d *c.Definition) { familyRemoveField(d, field) })
	familyInsertSavedQuery(t, f, c.QuerySpec{From: c.Source{SchemaID: grandchild}, Select: []string{field}}, 1)
	checkBlocked(removal)
	if _, err := f.engine.DB().Exec("DELETE FROM af_data_saved_queries WHERE tenant_id=?", f.p.TenantID); err != nil {
		t.Fatal(err)
	}
	familyCompleteChange(t, f, removal)
}

func TestSchemaFamilyInheritedTombstoneHistoricalConflict(t *testing.T) {
	parent := testDefinition()
	parent.ID = c.NewID()
	parent.Schema.DroppedFieldIDs = []string{c.NewID()}
	child := testDefinition()
	child.ID = c.NewID()
	child.TenantID = parent.TenantID
	child.Schema.Properties = []c.Property{{ID: parent.Schema.DroppedFieldIDs[0], Name: "旧子类本地复用", DataType: "string", Nullable: true}}
	child.Schema.BaseSchemaRef = &c.SchemaReference{ID: parent.ID}
	if _, err := c.CompileSchemaInheritance(child, &parent); err == nil {
		t.Fatal("historical parent tombstone did not block a conflicting local ID")
	}
	child.Schema.Properties = nil
	compiled, err := c.CompileSchemaInheritance(child, &parent)
	if err != nil {
		t.Fatal(err)
	}
	forged := cloneMigrationDefinition(compiled)
	forged.Schema.InheritedDroppedFields[0].InheritedFrom = c.NewID()
	if validateInheritanceRuntime(forged) == nil {
		t.Fatal("runtime accepted a tombstone from outside the ancestor chain")
	}
	forged = cloneMigrationDefinition(compiled)
	forged.Schema.DroppedFieldIDs = append(forged.Schema.DroppedFieldIDs, forged.Schema.InheritedDroppedFields[0].FieldID)
	if validateInheritanceRuntime(forged) == nil {
		t.Fatal("runtime accepted an inherited tombstone promoted to local ownership")
	}
}
