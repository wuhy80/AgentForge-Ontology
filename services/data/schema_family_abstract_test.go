package data

import (
	"context"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestSchemaFamilyAbstractPlannerHasNoDDLOrRowRefresh(t *testing.T) {
	old := testDefinition()
	next := cloneMigrationDefinition(old)
	next.Schema.Abstract = true
	plan, statements, err := schemaFamilyPlanner(c.SchemaFamilyAbstractV1)(old, next)
	if err != nil || len(statements) != 0 || !plan.requireEmpty || plan.refreshETags {
		t.Fatalf("bad abstract plan: %+v %v %v", plan, statements, err)
	}
	plan, statements, err = schemaFamilyPlanner(c.SchemaFamilyAbstractV1)(next, old)
	if err != nil || len(statements) != 0 || plan.requireEmpty || plan.refreshETags {
		t.Fatal("concrete conversion unexpectedly requires clearing descendants", err)
	}
	if _, _, err := schemaFamilyPlanner("")(old, next); err == nil {
		t.Fatal("ordinary addition opened abstract conversion")
	}
}

func TestMySQLSchemaFamilyAbstractRoundTripAndOriginalRecovery(t *testing.T) {
	f := newSubtypeFixture(t)
	for i, child := range f.children {
		f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(child.Definition.ID, "child", string(rune('A'+i)))}}, false, 200)
	}
	physical := &familyMetadataFixture{subtypeFixture: f}
	before := physical.physicalState(t)
	concrete := familyChangeManifest(t, f, c.SchemaFamilyAbstractV1, func(d *c.Definition) { d.Schema.Abstract = false })
	w := familyTestCall(t, f, "/internal/schema-families/preview", concrete)
	familyTestExpect(t, w, 200)
	for _, entry := range mutationDecode[c.SchemaFamilyMigrationResult](t, w).Members {
		if len(entry.Statements) != 0 {
			t.Fatal("abstract eligibility planned physical writes")
		}
	}
	receipt := physicalNameForAbstractTest("test_abstract_receipt_")
	last := concrete.Members[len(concrete.Members)-1].Definition.ID
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(receipt) + " BEFORE UPDATE ON af_data_schema_migrations FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + last + "' AND NEW.status='prepared' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='abstract receipt fault'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(receipt)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", concrete), 503)
	if !reflect.DeepEqual(before, physical.physicalState(t)) {
		t.Fatal("failed abstract preparation changed rows or physical tables")
	}
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(receipt)); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", concrete), 200)
	familyTestSetCurrent(f, concrete)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", concrete), 200)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", concrete), 200)
	if !reflect.DeepEqual(before, physical.physicalState(t)) {
		t.Fatal("abstract conversion rewrote descendant data, ETags or history")
	}
	if f.root.Definition.Schema.Abstract {
		t.Fatal("root remained abstract")
	}
	abstract := familyChangeManifest(t, f, c.SchemaFamilyAbstractV1, func(d *c.Definition) { d.Schema.Abstract = true })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", abstract), 200)
	// A producer admitted after preview must be detected under the final gates.
	job := c.NewID()
	if _, err := f.engine.DB().Exec(`INSERT INTO af_data_csv_imports (tenant_id,subject_id,id,schema_id,schema_etag,request_hash,fingerprint,total_chunks,expires_at)
 VALUES (?,?,?,?,?,'','',1,UTC_TIMESTAMP(6)+INTERVAL 1 HOUR)`, f.p.TenantID, f.p.Subject, job, f.root.Definition.ID, f.root.ETag); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", abstract), 422)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", abstract), 422)
	familyTestStatus(t, f, abstract, "ready")
	if _, err := f.engine.DB().Exec("DELETE FROM af_data_csv_imports WHERE tenant_id=? AND id=?", f.p.TenantID, job); err != nil {
		t.Fatal(err)
	}
	computation := c.NewID()
	if _, err := f.engine.DB().Exec("INSERT INTO af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload) VALUES (?,?,?,?,'record.lifecycle.transitioned','{}')", computation, f.p.TenantID, f.root.Definition.ID, c.NewID()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.DB().Exec("INSERT INTO af_data_lifecycle_computations (id,fingerprint,expires_at,status) VALUES (?,'',UTC_TIMESTAMP(6)-INTERVAL 1 HOUR,'pending')", computation); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", abstract), 422)
	if _, err := f.engine.DB().Exec("UPDATE af_data_lifecycle_computations SET status='failed' WHERE id=?", computation); err != nil {
		t.Fatal(err)
	}
	familyCompleteChange(t, f, abstract)
	if !f.root.Definition.Schema.Abstract {
		t.Fatal("root did not return to abstract")
	}
	result := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.root.Definition.ID, "root", "SHOULD-FAIL")}}, false, 200)
	if result.Committed || result.Error == nil || result.Error.Code != "abstract_schema" {
		t.Fatal("abstract conversion did not enforce ordinary write gate")
	}
	page := f.query(t, c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true, Select: []string{testFieldCode}, Page: c.Page{Limit: 10}}, 200)
	if len(page.Data) != 3 {
		t.Fatal("root flag incorrectly hid or changed concrete descendants")
	}
}

func physicalNameForAbstractTest(prefix string) string { return physical(prefix, c.NewID()) }

func TestMySQLSchemaFamilyAbstractDrainsWriterAndRechecksInstances(t *testing.T) {
	f := newSubtypeFixture(t)
	concrete := familyChangeManifest(t, f, c.SchemaFamilyAbstractV1, func(d *c.Definition) { d.Schema.Abstract = false })
	familyCompleteChange(t, f, concrete)
	abstract := familyChangeManifest(t, f, c.SchemaFamilyAbstractV1, func(d *c.Definition) { d.Schema.Abstract = true })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", abstract), 200)
	ctx := context.Background()
	tx, err := f.engine.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := f.core.gate(ctx, tx, f.p, f.root); err != nil {
		t.Fatal(err)
	}
	id := c.NewID()
	if _, err := tx.Exec("INSERT INTO "+quote(tableName(f.root.Definition.ID))+" (tenant_id,id,etag,"+quote(columnName(testFieldCode))+","+quote(columnName(testFieldDept))+") VALUES (?,?,?,?,?)", f.p.TenantID, id, c.NewID(), "在途新记录", "部门"); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- familyTestCall(t, f, "/internal/schema-families/prepare", abstract) }()
	select {
	case <-done:
		t.Fatal("abstract conversion bypassed admitted writer gate")
	case <-time.After(150 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case response := <-done:
		familyTestExpect(t, response, 422)
		if !strings.Contains(response.Body.String(), "schema_family_rejected") {
			t.Fatal("final instance check did not reject before closure")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("abstract conversion did not drain committed writer")
	}
	familyTestStatus(t, f, abstract, "ready")
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", abstract), 422)
	var exists bool
	if err := f.engine.DB().QueryRow("SELECT EXISTS(SELECT 1 FROM "+quote(tableName(f.root.Definition.ID))+" WHERE tenant_id=? AND id=?)", f.p.TenantID, id).Scan(&exists); err != nil || !exists {
		t.Fatal("abstract preflight deleted or moved existing record")
	}
}
