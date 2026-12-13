package data

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func reparentManifest(t *testing.T, f *subtypeFixture, parent *c.CurrentDefinition) c.SchemaFamilyMigration {
	t.Helper()
	input := c.LocalSchemaDeclarations(f.root.Definition)
	input.Schema.RetainedDeclarations = nil
	input.Schema.Properties, input.Schema.Indexes = nil, nil
	for _, p := range f.root.Definition.Schema.Properties {
		if p.InheritedFrom == "" {
			input.Schema.Properties = append(input.Schema.Properties, p)
		}
	}
	for _, index := range f.root.Definition.Schema.Indexes {
		if index.InheritedFrom == "" {
			input.Schema.Indexes = append(input.Schema.Indexes, index)
		}
	}
	input.Schema.BaseSchemaRef = nil
	var base *c.Definition
	if parent != nil {
		input.Schema.BaseSchemaRef, base = &c.SchemaReference{ID: parent.Definition.ID}, &parent.Definition
	}
	targetRoot, err := c.CompileSchemaReparent(f.root.Definition, input, base)
	if err != nil {
		t.Fatal(err)
	}
	m := c.SchemaFamilyMigration{OperationID: c.NewID(), RootID: f.root.Definition.ID, ChangeKind: c.SchemaFamilyReparentV1}
	targets := map[string]c.Definition{m.RootID: targetRoot}
	for _, previous := range append([]c.CurrentDefinition{f.root}, f.children...) {
		next := targetRoot
		if previous.Definition.ID != m.RootID {
			parent, ok := targets[previous.Definition.Schema.BaseSchemaRef.ID]
			if !ok {
				t.Fatal("fixture order is not topological")
			}
			next, err = c.CompileSchemaInheritance(c.LocalSchemaDeclarations(previous.Definition), &parent)
			if err != nil {
				t.Fatal(err)
			}
		}
		targets[next.ID] = next
		m.Members = append(m.Members, c.SchemaFamilyMigrationMember{OperationID: c.NewID(), Previous: previous, Definition: next, Digest: digest(next)})
	}
	seen := map[string]bool{}
	for _, id := range append(append([]string(nil), f.root.Definition.Schema.AncestorIDs...), targetRoot.Schema.AncestorIDs...) {
		if !seen[id] {
			m.Context = append(m.Context, f.defs[id])
			seen[id] = true
		}
	}
	c.SortSchemaFamilyContext(m.Context)
	m.ManifestDigest = c.SchemaFamilyMigrationDigest(m)
	if err := c.ValidateSchemaFamilyMigration(m); err != nil {
		t.Fatal(err)
	}
	return orderedFamily(m)
}

func installReparentDirectory(t *testing.T, f *subtypeFixture) {
	t.Helper()
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Tenant-ID") != f.p.TenantID || r.Header.Get("Authorization") != "Bearer "+f.core.cfg.ServiceToken {
			w.WriteHeader(404)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/internal/schemas/") {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/schemas/"), "/family")
			root, ok := f.defs[id]
			if !ok {
				w.WriteHeader(404)
				return
			}
			out := c.SchemaFamily{RootID: id, Definitions: []c.CurrentDefinition{root}}
			for other, current := range f.defs {
				if other != id && current.Definition.Schema != nil && slices.Contains(current.Definition.Schema.AncestorIDs, id) {
					out.Definitions = append(out.Definitions, current)
				}
			}
			writeJSON(w, 200, out)
			return
		}
		current, ok := f.defs[strings.TrimPrefix(r.URL.Path, "/metadata/definitions/")]
		if !ok {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, current)
	}))
	t.Cleanup(meta.Close)
	f.core.cfg.MetadataURL = meta.URL
	f.handler = NewHandler(f.core.cfg)
}

func newReparentFixture(t *testing.T, unique bool) (*subtypeFixture, c.CurrentDefinition, c.CurrentDefinition, string, string, string) {
	t.Helper()
	f := newSubtypeFixture(t)
	installReparentDirectory(t, f)
	oldField, gone, newField := c.NewID(), c.NewID(), c.NewID()
	old := c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindSchema, Name: "旧父分支", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: oldField, Name: "旧分支说明", DataType: "string", Nullable: true}, {ID: gone, Name: "已退役旧分支列", DataType: "string", Nullable: true, Deprecated: true}}, Indexes: []c.Index{{ID: c.NewID(), Name: "旧分支索引", FieldIDs: []string{oldField}}}}}
	oldCurrent := f.publishSubtype(t, old)
	removed := cloneMigrationDefinition(old)
	familyRemoveField(&removed, gone)
	drop := c.SchemaFamilyMigration{OperationID: c.NewID(), RootID: old.ID, ChangeKind: c.SchemaFamilyRemovalV1, Members: []c.SchemaFamilyMigrationMember{{OperationID: c.NewID(), Previous: oldCurrent, Definition: removed, Digest: digest(removed)}}}
	drop.ManifestDigest = c.SchemaFamilyMigrationDigest(drop)
	familyCompleteChange(t, f, drop)
	oldCurrent = f.defs[old.ID]
	initial := reparentManifest(t, f, &oldCurrent)
	familyCompleteChange(t, f, initial)
	newParent := c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindSchema, Name: "新父分支", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: newField, Name: "新父默认说明", DataType: "string", Required: true, Default: raw("新分支默认")}}, Indexes: []c.Index{{ID: c.NewID(), Name: "新分支索引", FieldIDs: []string{newField}, Unique: unique}}}}
	newCurrent := f.publishSubtype(t, newParent)
	return f, oldCurrent, newCurrent, oldField, gone, newField
}

func TestMySQLSchemaFamilyReparentValuesAndAncestorReservations(t *testing.T) {
	f, oldParent, newParent, oldField, gone, newField := newReparentFixture(t, false)
	for i, child := range f.children {
		op := transactionCreate(child.Definition.ID, fmt.Sprintf("row-%d", i), fmt.Sprintf("各表编号%d", i))
		op.Values[oldField], op.Values[testFieldPrice] = raw(fmt.Sprintf("各表旧值🙂%d", i)), raw("9007199254740993.001")
		f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{op}}, false, 200)
	}
	beforeRows := f.query(t, c.QuerySpec{From: c.Source{SchemaID: oldParent.Definition.ID}, IncludeSubtypes: true, Select: []string{oldField}, Page: c.Page{Limit: 1}}, 200)
	if !beforeRows.HasMore {
		t.Fatal("old branch query needs cursor")
	}
	previousValues := f.query(t, c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true, Select: []string{oldField, testFieldPrice}, Page: c.Page{Limit: 10}}, 200)
	valuesByID := map[string]c.Instance{}
	for _, row := range previousValues.Data {
		valuesByID[row.SchemaID+":"+row.ID] = row
	}
	physical := &familyMetadataFixture{subtypeFixture: f}
	before := physical.physicalState(t)
	m := reparentManifest(t, f, &newParent)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", m), 200)
	if !reflect.DeepEqual(before, physical.physicalState(t)) {
		t.Fatal("reparent preview changed physical state")
	}
	ctx := context.Background()
	conn, err := f.engine.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var database string
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
		t.Fatal(err)
	}
	lock := "af_schema_" + digest([]string{database, f.p.TenantID, oldParent.Definition.ID})[:48]
	var acquired int
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?,0)", lock).Scan(&acquired); err != nil || acquired != 1 {
		t.Fatal("cannot hold ancestor structural lock", err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 409)
	if err := conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", lock).Scan(&acquired); err != nil || acquired != 1 {
		t.Fatal(err)
	}
	receipt := physicalNameForAbstractTest("test_reparent_receipt_")
	last := m.Members[len(m.Members)-1].Definition.ID
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(receipt) + " BEFORE UPDATE ON af_data_schema_migrations FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' AND NEW.definition_id='" + last + "' AND NEW.status='prepared' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='reparent receipt fault'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(receipt)) })
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 503)
	prepared := physical.physicalState(t)
	for _, context := range m.Context {
		var status, reserved string
		if err := f.engine.DB().QueryRow("SELECT g.status,m.family_operation_id FROM af_data_gates g JOIN af_data_schema_family_members m ON m.tenant_id=g.tenant_id AND m.definition_id=g.definition_id WHERE g.tenant_id=? AND g.definition_id=?", f.p.TenantID, context.Definition.ID).Scan(&status, &reserved); err != nil || status != "ready" || reserved != m.OperationID {
			t.Fatal("ancestor did not remain ready under durable structural reservation", err)
		}
		candidate := cloneMigrationDefinition(context.Definition)
		candidate.Name += "不可修改"
		ordinary := c.PrepareRequest{OperationID: c.NewID(), PreviousDigest: context.ETag, Definition: candidate, Digest: digest(candidate)}
		familyTestExpect(t, familyTestCall(t, f, "/internal/publications/prepare", ordinary), 409)
	}
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(receipt)); err != nil {
		t.Fatal(err)
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	if !reflect.DeepEqual(prepared, physical.physicalState(t)) {
		t.Fatal("reparent receipt recovery recopied defaults or ETags")
	}
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 409)
	familyTestSetCurrent(f, m)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 200)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/activate", m), 200)
	if !reflect.DeepEqual(prepared, physical.physicalState(t)) {
		t.Fatal("reparent replay changed already prepared data")
	}
	for _, member := range m.Members {
		if err := verifyTable(ctx, f.engine.DB(), member.Definition); err != nil {
			t.Fatal(err)
		}
		if len(member.Definition.Schema.RetainedDeclarations) != 3 {
			t.Fatal("old field/index/tombstone were not retained")
		}
		for _, mark := range member.Definition.Schema.RetainedDeclarations {
			if mark.DeclaredBy != oldParent.Definition.ID || mark.RetainedBy != m.RootID {
				t.Fatal("reparent overwrote original source")
			}
		}
	}
	var reserved int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_schema_family_members WHERE tenant_id=? AND family_operation_id=?", f.p.TenantID, m.OperationID).Scan(&reserved); err != nil || reserved != 0 {
		t.Fatal("activation did not release ancestor reservations", err)
	}
	oldQuery := c.QuerySpec{From: c.Source{SchemaID: oldParent.Definition.ID}, IncludeSubtypes: true, Select: []string{oldField}, Page: c.Page{Limit: 10}}
	if result := f.query(t, oldQuery, 200); len(result.Data) != 0 {
		t.Fatal("old branch still discovered moved instances")
	}
	oldQuery.Page.Cursor = beforeRows.NextCursor
	oldQuery.Page.Limit = 1
	f.query(t, oldQuery, 422)
	page := f.query(t, c.QuerySpec{From: c.Source{SchemaID: newParent.Definition.ID}, IncludeSubtypes: true, Select: []string{newField}, Page: c.Page{Limit: 10}}, 200)
	if len(page.Data) != 3 {
		t.Fatal("new branch did not discover moved instances")
	}
	moved := f.query(t, c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true, Select: []string{oldField, testFieldPrice, newField}, Page: c.Page{Limit: 10}}, 200)
	for _, row := range moved.Data {
		old := valuesByID[row.SchemaID+":"+row.ID]
		if string(row.Values[newField]) != `"新分支默认"` || string(row.Values[testFieldPrice]) != string(old.Values[testFieldPrice]) || string(row.Values[oldField]) != string(old.Values[oldField]) || row.ETag == old.ETag {
			t.Fatal("reparent changed old values or did not initialize new parent field")
		}
	}
	// Detaching from the new parent adds no physical field. Every retained
	// declaration and old value still survives, without another ETag rotation.
	detach := reparentManifest(t, f, nil)
	stateBeforeDetach := physical.physicalState(t)
	previewDetach := familyTestCall(t, f, "/internal/schema-families/preview", detach)
	familyTestExpect(t, previewDetach, 200)
	for _, member := range mutationDecode[c.SchemaFamilyMigrationResult](t, previewDetach).Members {
		if len(member.Statements) != 0 {
			t.Fatal("detaching preserved fields but planned extra writes")
		}
	}
	familyCompleteChange(t, f, detach)
	if !reflect.DeepEqual(stateBeforeDetach, physical.physicalState(t)) {
		t.Fatal("metadata-only detachment rewrote physical rows or ETags")
	}
	newLocal := cloneMigrationDefinition(f.root.Definition)
	newLocal.ID, newLocal.Name = c.NewID(), "迁移后新子类型"
	newLocal.Schema.BaseSchemaRef, newLocal.Schema.Abstract = &c.SchemaReference{ID: f.root.Definition.ID}, false
	newLocal.Schema.AncestorIDs, newLocal.Schema.Properties, newLocal.Schema.Indexes, newLocal.Schema.RetainedDeclarations, newLocal.Schema.InheritedDroppedFields = nil, nil, nil, nil, nil
	fresh, err := c.CompileSchemaInheritance(newLocal, &f.root.Definition)
	if err != nil {
		t.Fatal(err)
	}
	f.publishSubtype(t, fresh)
	fresh.Schema.Properties = append(fresh.Schema.Properties, c.Property{ID: gone, Name: "试图复用永久删除", DataType: "string", Nullable: true})
	if _, err := c.CompileSchemaInheritance(fresh, &f.root.Definition); err == nil {
		t.Fatal("old parent tombstone was resurrected after reparent")
	}
}

func TestMySQLSchemaFamilyReparentNewParentUniqueConflict(t *testing.T) {
	f, _, parent, _, _, _ := newReparentFixture(t, true)
	for i := 0; i < 2; i++ {
		f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.children[2].Definition.ID, fmt.Sprintf("unique-%d", i), fmt.Sprintf("编号%d", i))}}, false, 200)
	}
	m := reparentManifest(t, f, &parent)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/preview", m), 422)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", m), 422)
	familyTestStatus(t, f, m, "ready")
	for _, member := range m.Members {
		if err := verifyTable(context.Background(), f.engine.DB(), member.Previous.Definition); err != nil {
			t.Fatal("rejected new ancestor index partially changed a member", err)
		}
	}
}
