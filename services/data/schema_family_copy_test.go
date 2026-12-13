package data

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func familyCopyTargets(d *c.Definition, targets ...string) {
	for i, source := range d.Schema.Properties[:2] {
		target := source
		target.ID, target.Name, target.BackfillFromFieldID = targets[i], source.Name+"复制", source.ID
		target.Nullable, target.Required, target.Default = true, false, nil
		d.Schema.Properties = append(d.Schema.Properties, target)
	}
}

func TestSchemaFamilyCopyPlannerRequiresInstructions(t *testing.T) {
	old := testDefinition()
	next := cloneMigrationDefinition(old)
	familyCopyTargets(&next, c.NewID(), c.NewID())
	copies := c.SchemaFamilyCopies(old, next)
	plan, statements, err := schemaFamilyPlanner(c.SchemaFamilyCopyV1, copies)(old, next)
	if err != nil || !plan.refreshETags || len(plan.Properties) != 2 || len(statements) != 3 || !strings.Contains(statements[2], quote(columnName(testFieldCode))) || !strings.Contains(statements[2], quote(columnName(testFieldPrice))) {
		t.Fatalf("missing explicit copy plan: %v %v", statements, err)
	}
	if _, _, err := schemaFamilyPlanner(c.SchemaFamilyCopyV1)(old, next); err == nil {
		t.Fatal("copy kind silently regenerated missing instructions")
	}
	if _, _, err := schemaFamilyPlanner("")(old, next); err == nil {
		t.Fatal("legacy kind accepted copying")
	}
}

func TestMySQLSchemaFamilyCopyValuesAndRecovery(t *testing.T) {
	f := newSubtypeFixture(t)
	targetText, targetDecimal := c.NewID(), c.NewID()
	prices := []string{"9007199254740993.001", "0.002", ""}
	for i, child := range f.children {
		op := transactionCreate(child.Definition.ID, fmt.Sprintf("copy-%d", i), fmt.Sprintf("独立中文⚙️%d", i))
		if prices[i] != "" {
			op.Values[testFieldPrice] = raw(prices[i])
		} else {
			op.Values[testFieldPrice] = nil
			delete(op.Values, testFieldPrice)
		}
		f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{op}}, false, 200)
	}
	metadata := &familyMetadataFixture{subtypeFixture: f}
	before := metadata.physicalState(t)
	m := familyChangeManifest(t, f, c.SchemaFamilyCopyV1, func(d *c.Definition) { familyCopyTargets(d, targetText, targetDecimal) })
	w := familyTestCall(t, f, "/internal/schema-families/preview", m)
	familyTestExpect(t, w, 200)
	for _, entry := range mutationDecode[c.SchemaFamilyMigrationResult](t, w).Members {
		if len(entry.Statements) != 3 || !strings.Contains(entry.Statements[2], quote(columnName(testFieldPrice))) {
			t.Fatal("copy preview used NULL/default rather than member source columns")
		}
	}
	if !reflect.DeepEqual(before, metadata.physicalState(t)) {
		t.Fatal("preview copied values")
	}
	// Interrupt after ADD COLUMN but before the member's copy/ETag/evidence
	// transaction. The next retry must perform that one copy, not skip it.
	failID := ""
	for _, member := range m.Members {
		if !member.Definition.Schema.Abstract {
			failID = member.Definition.ID
		}
	}
	trigger := physical("test_family_copy_update_", c.NewID())
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE UPDATE ON " + quote(tableName(failID)) + " FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='copy transaction fault'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 503)
	var closed int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_schema_family_members m JOIN af_data_gates g ON g.tenant_id=m.tenant_id AND g.definition_id=m.definition_id WHERE m.tenant_id=? AND m.family_operation_id=? AND g.status IN ('preparing','prepared')", f.p.TenantID, m.OperationID).Scan(&closed); err != nil || closed != len(m.Members) {
		t.Fatal("copy failure did not keep the entire family closed", err)
	}
	var ready bool
	if err := f.engine.DB().QueryRow("SELECT backfilled FROM af_data_schema_migrations WHERE tenant_id=? AND definition_id=?", f.p.TenantID, failID).Scan(&ready); err != nil || ready {
		t.Fatal("failed copy transaction claimed completion or lost evidence", err)
	}
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	receipt := physical("test_family_copy_receipt_", c.NewID())
	receiptID := m.Members[len(m.Members)-1].Definition.ID
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(receipt) + " BEFORE UPDATE ON af_data_schema_migrations FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + receiptID + "' AND NEW.status='prepared' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='copy receipt fault'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(receipt)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 503)
	copied := metadata.physicalState(t)
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(receipt)); err != nil {
		t.Fatal(err)
	}
	// Any repeated business UPDATE now fails. Prepared receipt recovery and
	// activation must only finish evidence/gates, preserving the copied values.
	for _, child := range f.children {
		guard := physical("test_family_copy_once_", child.Definition.ID)
		if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(guard) + " BEFORE UPDATE ON " + quote(tableName(child.Definition.ID)) + " FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='copy cannot repeat'"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(guard)) })
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 409)
	familyTestSetCurrent(f, m)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	if !reflect.DeepEqual(copied, metadata.physicalState(t)) {
		t.Fatal("copy receipt recovery or replay changed completed rows")
	}
	for key, value := range before {
		if strings.Contains(key, ":row:") && copied[key] == value {
			t.Fatal("copy did not rotate each concrete row ETag")
		}
	}
	if copied["af_data_record_history"] != before["af_data_record_history"] || copied["af_data_outbox"] != before["af_data_outbox"] {
		t.Fatal("schema backfill unexpectedly generated business history/events")
	}
	page := f.query(t, c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true, Select: []string{testFieldCode, testFieldPrice, targetText, targetDecimal}, Page: c.Page{Limit: 10}}, 200)
	if len(page.Data) != 3 {
		t.Fatal("copy lost concrete rows")
	}
	for _, row := range page.Data {
		if string(row.Values[targetText]) != string(row.Values[testFieldCode]) || string(row.Values[targetDecimal]) != string(row.Values[testFieldPrice]) {
			t.Fatalf("copy mixed tables, NULL or exact values: %+v", row.Values)
		}
	}
	// A fresh subtype inherits declarations, never the old one-time commands.
	local := cloneMigrationDefinition(f.root.Definition)
	local.ID, local.Name = c.NewID(), "复制后新建类型"
	local.Schema.BaseSchemaRef, local.Schema.AncestorIDs, local.Schema.Abstract = &c.SchemaReference{ID: f.root.Definition.ID}, nil, false
	local.Schema.Properties, local.Schema.Indexes = nil, nil
	d, err := c.CompileSchemaInheritance(local, &f.root.Definition)
	if err != nil {
		t.Fatal(err)
	}
	created := f.publishSubtype(t, d)
	for _, property := range created.Definition.Schema.Properties {
		if property.BackfillFromFieldID != "" {
			t.Fatal("new subtype inherited a copy command")
		}
	}
}

func TestMySQLSchemaFamilyCopyUniqueConflictLeavesAllMembersReady(t *testing.T) {
	f := newSubtypeFixture(t)
	child := f.children[2].Definition.ID
	for i := 0; i < 2; i++ {
		op := transactionCreate(child, fmt.Sprintf("duplicate-copy-%d", i), "重复复制值")
		f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{op}}, false, 200)
	}
	target, unused := c.NewID(), c.NewID()
	m := familyChangeManifest(t, f, c.SchemaFamilyCopyV1, func(d *c.Definition) {
		familyCopyTargets(d, target, unused)
		d.Schema.Indexes = append(d.Schema.Indexes, c.Index{ID: c.NewID(), Name: "复制字段唯一", Unique: true, FieldIDs: []string{target}})
	})
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", m), 422)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 422)
	familyTestStatus(t, f, m, "ready")
	for _, item := range m.Members {
		if err := verifyTable(context.Background(), f.engine.DB(), item.Previous.Definition); err != nil {
			t.Fatal("rejected copy partially added columns", err)
		}
		var op string
		if err := f.engine.DB().QueryRow("SELECT family_operation_id FROM af_data_schema_family_members WHERE tenant_id=? AND definition_id=?", f.p.TenantID, item.Definition.ID).Scan(&op); err != sql.ErrNoRows {
			t.Fatal("rejected copy reserved a member")
		}
	}
}
