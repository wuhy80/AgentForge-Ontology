package data

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestFamilyDefinitionDigestPreservesEnumBinding(t *testing.T) {
	d := c.Definition{Schema: &c.Schema{Properties: []c.Property{
		{ID: "field", DataType: "string", EnumID: "state", InheritedFrom: "parent"},
	}}}
	stored := digest(d)
	prop := &d.Schema.Properties[0]
	prop.EnumValues = []c.EnumValue{{Code: "ok", Label: "有效"}}
	prop.EnumETag = "revision"
	if familyDefinitionDigest(d) != stored || prop.EnumETag == "" || len(prop.EnumValues) != 1 {
		t.Fatal("hydration must not affect the stored digest or mutate the current definition")
	}
	prop.EnumID = "other"
	if familyDefinitionDigest(d) == stored {
		t.Fatal("changed enum binding matched the original schema")
	}
	prop.EnumID, prop.InheritedFrom = "state", "other"
	if familyDefinitionDigest(d) == stored {
		t.Fatal("changed field provenance matched the original schema")
	}
}

func familyTestManifest(t *testing.T, f *subtypeFixture, indexes ...c.Index) (c.SchemaFamilyMigration, c.Property) {
	t.Helper()
	field := c.Property{ID: c.NewID(), Name: "族新增字段", DataType: "string", Default: raw("统一默认")}
	nextRoot := cloneMigrationDefinition(f.root.Definition)
	nextRoot.Schema.Properties = append(nextRoot.Schema.Properties, field)
	nextRoot.Schema.Indexes = append(nextRoot.Schema.Indexes, indexes...)
	m := c.SchemaFamilyMigration{OperationID: c.NewID(), RootID: f.root.Definition.ID}
	nextByID := map[string]c.Definition{nextRoot.ID: nextRoot}
	for _, previous := range append([]c.CurrentDefinition{f.root}, f.children...) {
		next := nextRoot
		if previous.Definition.ID != nextRoot.ID {
			parent := nextByID[previous.Definition.Schema.BaseSchemaRef.ID]
			var err error
			next, err = c.CompileSchemaInheritance(previous.Definition, &parent)
			if err != nil {
				t.Fatal(err)
			}
		}
		nextByID[next.ID] = next
		m.Members = append(m.Members, c.SchemaFamilyMigrationMember{OperationID: c.NewID(), Previous: previous, Definition: next, Digest: digest(next)})
	}
	m.ManifestDigest = c.SchemaFamilyManifestDigest(m.RootID, m.Members)
	if err := c.ValidateSchemaFamilyMigration(m); err != nil {
		t.Fatal(err)
	}
	return orderedFamily(m), field
}

func familyTestCall(t *testing.T, f *subtypeFixture, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", path, bytes.NewReader(mustMutationJSON(t, body)))
	r.Header.Set("Authorization", "Bearer "+f.core.cfg.ServiceToken)
	r.Header.Set("X-Tenant-ID", f.p.TenantID)
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func familyTestStatus(t *testing.T, f *subtypeFixture, m c.SchemaFamilyMigration, want string) {
	t.Helper()
	for _, item := range m.Members {
		var status string
		if err := f.engine.DB().QueryRow(f.core.platformBind("SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=?"), f.p.TenantID, item.Definition.ID).Scan(&status); err != nil || status != want {
			t.Fatalf("member status=%s want=%s: %v", status, want, err)
		}
	}
}

func familyTestExpect(t *testing.T, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("family HTTP %d want %d: %s", w.Code, code, w.Body)
	}
}

func familyTestSetCurrent(f *subtypeFixture, m c.SchemaFamilyMigration) {
	for _, item := range m.Members {
		current := c.CurrentDefinition{Definition: item.Definition, ETag: item.Digest, Status: "active"}
		f.defs[item.Definition.ID] = current
		if f.root.Definition.ID == current.Definition.ID {
			f.root = current
		}
		for i := range f.children {
			if f.children[i].Definition.ID == current.Definition.ID {
				f.children[i] = current
			}
		}
	}
}

func TestSchemaFamilyPrivateValidation(t *testing.T) {
	secret := strings.Repeat("x", 32)
	h := NewHandler(Config{ServiceToken: secret})
	for _, action := range []string{"preview", "prepare", "activate"} {
		for _, token := range []string{"", secret} {
			r := httptest.NewRequest("POST", "/internal/schema-families/"+action, strings.NewReader(`{}`))
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("X-Tenant-ID", "tenant")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			want := 401
			if token == secret {
				want = 422
			}
			familyTestExpect(t, w, want)
		}
	}
}

func TestMySQLSchemaFamilyAdditionAndRecovery(t *testing.T) {
	f := newSubtypeFixture(t)
	ops := []c.TransactionOperation{}
	for i, child := range f.children {
		ops = append(ops, transactionCreate(child.Definition.ID, string(rune('a'+i)), string(rune('A'+i))))
	}
	f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: ops}, false, 200)
	before := f.query(t, c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true, Select: []string{testFieldCode}, Page: c.Page{Limit: 1}}, 200)
	if !before.HasMore {
		t.Fatal("fixture needs a continuation cursor")
	}
	m, field := familyTestManifest(t, f, c.Index{ID: c.NewID(), Name: "族编码唯一", Unique: true, FieldIDs: []string{testFieldCode}})
	w := familyTestCall(t, f, "/internal/schema-families/preview", m)
	familyTestExpect(t, w, 200)
	preview := mutationDecode[c.SchemaFamilyMigrationResult](t, w)
	if len(preview.Members) != len(m.Members) || len(preview.Members[0].Statements) == 0 {
		t.Fatal("missing full-family preview")
	}
	familyTestStatus(t, f, m, "ready")
	// Fail a concrete member after at least one earlier member. Its added
	// column survives the failed backfill; retry must recognize that shape.
	var failMember c.SchemaFamilyMigrationMember
	for i := len(m.Members) - 1; i >= 1; i-- {
		if !m.Members[i].Definition.Schema.Abstract {
			failMember = m.Members[i]
			break
		}
	}
	trigger := physical("test_family_", c.NewID())
	_, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE UPDATE ON " + quote(tableName(failMember.Definition.ID)) + " FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected family backfill failure'")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	w = familyTestCall(t, f, "/internal/schema-families/prepare", m)
	familyTestExpect(t, w, 503)
	if !strings.Contains(w.Body.String(), "schema_family_incomplete") {
		t.Fatal("failed prepare was not recoverable")
	}
	for _, item := range m.Members {
		var status string
		if err := f.engine.DB().QueryRow("SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=?", f.p.TenantID, item.Definition.ID).Scan(&status); err != nil || status == "ready" {
			t.Fatal("failed family exposed one member")
		}
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 409)
	familyTestSetCurrent(f, m)
	for _, item := range m.Members {
		familyTestExpect(t, familyTestCall(t, f, "/internal/publications/activate", c.ActivateRequest{OperationID: item.OperationID, DefinitionID: item.Definition.ID, Digest: item.Digest}), 409)
		familyTestExpect(t, familyTestCall(t, f, "/internal/publications/prepare", familyPrepareRequest(item)), 409)
		familyTestExpect(t, familyTestCall(t, f, "/internal/definitions/"+item.Definition.ID+"/managed-storage-recovery", map[string]any{"digest": item.Digest, "restore": true}), 409)
	}
	changed := m
	changed.Members = append([]c.SchemaFamilyMigrationMember(nil), m.Members...)
	changed.Members[0].OperationID = c.NewID()
	changed.ManifestDigest = c.SchemaFamilyManifestDigest(changed.RootID, changed.Members)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", changed), 409)
	var root c.SchemaFamilyMigrationMember
	for _, item := range m.Members {
		if item.Definition.ID == m.RootID {
			root = item
		}
	}
	partial := m
	partial.Members = []c.SchemaFamilyMigrationMember{root}
	partial.ManifestDigest = c.SchemaFamilyManifestDigest(partial.RootID, partial.Members)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", partial), 409)
	if _, err = f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	familyTestStatus(t, f, m, "prepared")
	// A lost prepare response must not apply defaults a second time.
	if _, err = f.engine.DB().Exec("UPDATE "+quote(tableName(failMember.Definition.ID))+" SET "+quote(columnName(field.ID))+"=?", "保留已完成值"); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	f.defs[failMember.Definition.ID] = failMember.Previous
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 409)
	familyTestStatus(t, f, m, "prepared")
	familyTestSetCurrent(f, m)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	familyTestStatus(t, f, m, "ready")
	var reservations int
	if err = f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_schema_family_members WHERE tenant_id=?", f.p.TenantID).Scan(&reservations); err != nil || reservations != 0 {
		t.Fatal("activation did not release the complete family")
	}
	var value string
	if err = f.engine.DB().QueryRow("SELECT " + quote(columnName(field.ID)) + " FROM " + quote(tableName(failMember.Definition.ID)) + " LIMIT 1").Scan(&value); err != nil || value != "保留已完成值" {
		t.Fatal("retry repeated the backfill")
	}
	for _, item := range m.Members {
		if err := verifyTable(context.Background(), f.engine.DB(), item.Definition); err != nil {
			t.Fatal(err)
		}
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	query := c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true, Select: []string{testFieldCode, field.ID}, Page: c.Page{Limit: 10}}
	after := f.query(t, query, 200)
	if len(after.Data) != 3 {
		t.Fatal("family migration changed concrete instance count")
	}
	for _, row := range after.Data {
		want := "统一默认"
		if row.SchemaID == failMember.Definition.ID {
			want = "保留已完成值"
		}
		if string(row.Values[field.ID]) != string(raw(want)) {
			t.Fatal("inherited field default or stable identity was lost")
		}
	}
	query.Select = []string{testFieldCode}
	query.Page = c.Page{Limit: 1, Cursor: before.NextCursor}
	f.query(t, query, 422)
}

func TestMySQLSchemaFamilyPreflightAndOldExecutor(t *testing.T) {
	f := newSubtypeFixture(t)
	child := f.children[0]
	f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(child.Definition.ID, "one", "A"), transactionCreate(child.Definition.ID, "two", "B")}}, false, 200)
	m, _ := familyTestManifest(t, f, c.Index{ID: c.NewID(), Name: "冲突部门唯一", Unique: true, FieldIDs: []string{testFieldDept}})
	w := familyTestCall(t, f, "/internal/schema-families/prepare", m)
	familyTestExpect(t, w, 422)
	if !strings.Contains(w.Body.String(), "schema_family_rejected") {
		t.Fatal("deterministic preflight did not declare safe rejection")
	}
	familyTestStatus(t, f, m, "ready")
	var count int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_schema_families WHERE tenant_id=?", f.p.TenantID).Scan(&count); err != nil || count != 0 {
		t.Fatal("rejected plan persisted partial evidence")
	}
	m, _ = familyTestManifest(t, f)
	ctx := context.Background()
	conn, err := f.engine.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var database string
	if err = conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
		t.Fatal(err)
	}
	lockName := "af_schema_" + digest([]string{database, f.p.TenantID, m.Members[len(m.Members)-1].Definition.ID})[:48]
	var locked int
	if err = conn.QueryRowContext(ctx, "SELECT GET_LOCK(?,0)", lockName).Scan(&locked); err != nil || locked != 1 {
		t.Fatal("cannot hold old executor lock")
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 409)
	familyTestStatus(t, f, m, "ready")
	if err = conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", lockName).Scan(&locked); err != nil || locked != 1 {
		t.Fatal("cannot release old executor")
	}
	// A pre-existing business operation holds the last gate. No earlier gate
	// may be durably closed until that operation has drained.
	tx, err := f.engine.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, "SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=? FOR SHARE", f.p.TenantID, m.Members[len(m.Members)-1].Definition.ID).Scan(new(string)); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- familyTestCall(t, f, "/internal/schema-families/prepare", m) }()
	select {
	case response := <-done:
		t.Fatalf("family did not drain business gate: %d", response.Code)
	case <-time.After(150 * time.Millisecond):
	}
	familyTestStatus(t, f, m, "ready")
	// Bypass the process-wide HTTP admission slot to exercise actual storage
	// coordination while the first request is waiting on a business gate.
	_, busy := f.core.prepareSchemaFamily(ctx, m)
	var busyDetail *apiError
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case response := <-done:
		familyTestExpect(t, response, 200)
	case <-time.After(10 * time.Second):
		t.Fatal("family failed to resume after business operation")
	}
	if !errors.As(busy, &busyDetail) || busyDetail.code != "schema_family_busy" {
		t.Fatalf("concurrent family did not respect all schema locks: %v", busy)
	}
	familyTestStatus(t, f, m, "prepared")
}

func TestMySQLSchemaFamilyAtomicActivation(t *testing.T) {
	f := newSubtypeFixture(t)
	m, _ := familyTestManifest(t, f)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	familyTestSetCurrent(f, m)
	trigger := physical("test_activate_", c.NewID())
	_, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE UPDATE ON af_data_gates FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + m.Members[len(m.Members)-1].Definition.ID + "' AND NEW.status='ready' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected family activate failure'; END IF; END")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 500)
	familyTestStatus(t, f, m, "prepared")
	if _, err = f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	familyTestStatus(t, f, m, "ready")
}

func TestMySQLSchemaFamilyClosureAndBackfillReceiptFailures(t *testing.T) {
	f := newSubtypeFixture(t)
	child := f.children[0]
	f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(child.Definition.ID, "one", "A")}}, false, 200)
	m, field := familyTestManifest(t, f)
	trigger := physical("test_close_", c.NewID())
	_, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE UPDATE ON af_data_gates FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + m.Members[len(m.Members)-1].Definition.ID + "' AND NEW.status='preparing' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected family close failure'; END IF; END")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 500)
	familyTestStatus(t, f, m, "ready")
	for _, table := range []string{"af_data_schema_families", "af_data_schema_family_members", "af_data_schema_migrations"} {
		var count int
		if err = f.engine.DB().QueryRow("SELECT COUNT(*) FROM "+table+" WHERE tenant_id=?", f.p.TenantID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("closure rollback retained %s: %d %v", table, count, err)
		}
	}
	if _, err = f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	receiptTrigger := physical("test_receipt_", c.NewID())
	_, err = f.engine.DB().Exec("CREATE TRIGGER " + quote(receiptTrigger) + " BEFORE UPDATE ON af_data_schema_migrations FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + child.Definition.ID + "' AND NEW.status='prepared' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected family prepare receipt failure'; END IF; END")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(receiptTrigger)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 503)
	var backfilled bool
	if err = f.engine.DB().QueryRow("SELECT backfilled FROM af_data_schema_migrations WHERE tenant_id=? AND definition_id=?", f.p.TenantID, child.Definition.ID).Scan(&backfilled); err != nil || !backfilled {
		t.Fatal("committed backfill evidence missing after receipt failure")
	}
	if _, err = f.engine.DB().Exec("UPDATE "+quote(tableName(child.Definition.ID))+" SET "+quote(columnName(field.ID))+"=?", "保留回填结果"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.engine.DB().Exec("DROP TRIGGER " + quote(receiptTrigger)); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	familyTestSetCurrent(f, m)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	var value string
	if err = f.engine.DB().QueryRow("SELECT " + quote(columnName(field.ID)) + " FROM " + quote(tableName(child.Definition.ID)) + " LIMIT 1").Scan(&value); err != nil || value != "保留回填结果" {
		t.Fatal("receipt retry repeated the completed backfill")
	}
}
