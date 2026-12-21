package identity_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func familyPolicyDigest(d c.Definition) string {
	raw, _ := json.Marshal(d)
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

// Real identity HTTP, CSRF/session validation and policy validation run against
// isolated MySQL. The family manifest represents Metadata's durable intent.
func TestMySQLPolicyRejectsInFlightFamilyAlteration(t *testing.T) {
	testPolicyRejectsInFlightFamilyAlteration(t, "mysql")
}

func TestPostgreSQLPolicyRejectsInFlightFamilyAlteration(t *testing.T) {
	testPolicyRejectsInFlightFamilyAlteration(t, "postgresql")
}

func testPolicyRejectsInFlightFamilyAlteration(t *testing.T, driver string) {
	f := newGroupFixtureDB(t, driver)
	t.Cleanup(func() {
		for _, table := range []string{"af_meta_schema_family_publications", "af_meta_tenant_guards", "af_meta_publications", "af_meta_definitions", "af_identity_sessions", "af_identity_audit", "af_identity_roles", "af_identity_users", "af_identity_tenants"} {
			if _, err := f.db.Exec(fixtureSQL(f.db, "DELETE FROM "+table+" WHERE tenant_id=?"), f.tenant); err != nil {
				t.Error(err)
			}
		}
	})
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(fixtureSQL(f.db, query), args...); err != nil {
			t.Fatal(err)
		}
	}
	role := f.seedRoles(1)[0]
	field, otherField := c.NewID(), c.NewID()
	root := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: "族基类", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: field, Name: "金额", DataType: "decimal", Precision: 12, Scale: 2, Nullable: true}, {ID: otherField, Name: "说明", DataType: "string", Nullable: true}}}}
	root.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "用户匹配", Unique: true, FieldIDs: []string{otherField}}}
	child := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: root.CategoryID, GroupID: root.GroupID, Kind: c.KindSchema, Name: "族子类", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: root.ID}}}
	var err error
	child, err = c.CompileSchemaInheritance(child, &root)
	if err != nil {
		t.Fatal(err)
	}
	grand := child
	grand.ID, grand.Name = c.NewID(), "族孙类"
	grand.Schema = &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: child.ID}}
	grand, err = c.CompileSchemaInheritance(grand, &child)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []c.Definition{root, child, grand} {
		raw, _ := json.Marshal(d)
		exec("INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,current_json,current_digest,status) VALUES (?,?,?,?,?,?,?,?,?,'active')", d.ID, f.tenant, d.CategoryID, d.GroupID, d.Kind, d.Name, []byte(d.Name), string(raw), familyPolicyDigest(d))
	}
	policy := f.policy()
	targetPolicy := c.PermissionPolicy{Rules: append([]c.PermissionRule(nil), policy.Current.Rules...)}
	targetPolicy.Rules = append(targetPolicy.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role, Effect: "allow", Operation: "instance.read", ResourceID: grand.ID, ReadFields: []string{field}})
	// The draft predates the operation. Publication still has to recheck it.
	saved := f.request("PUT", "/metadata/admin/policy", &f.admin, policy.ETag, targetPolicy)
	f.check(saved, 200)
	policy = groupDecode[c.PolicyRecord](t, saved)

	manifest := c.SchemaFamilyMigration{OperationID: c.NewID(), RootID: root.ID, ChangeKind: c.SchemaFamilyAlterationV1}
	for _, old := range []c.Definition{root, child, grand} {
		raw, _ := json.Marshal(old)
		var next c.Definition
		_ = json.Unmarshal(raw, &next)
		next.Schema.Properties[0].Precision = 18
		manifest.Members = append(manifest.Members, c.SchemaFamilyMigrationMember{OperationID: c.NewID(), Previous: c.CurrentDefinition{Definition: old, ETag: familyPolicyDigest(old), Status: "active"}, Definition: next, Digest: familyPolicyDigest(next)})
	}
	manifest.ManifestDigest = c.SchemaFamilyManifestDigest(root.ID, manifest.Members, manifest.ChangeKind)
	if err = c.ValidateSchemaFamilyMigration(manifest); err != nil {
		t.Fatal(err)
	}
	candidate, _ := json.Marshal(manifest.Members[0].Definition)
	rawManifest, _ := json.Marshal(manifest)
	exec("INSERT INTO af_meta_publications (id,tenant_id,definition_id,candidate_json,candidate_digest,previous_digest,status,error_text) VALUES (?,?,?,?,?,?,'preparing','')", manifest.OperationID, f.tenant, root.ID, string(candidate), manifest.Members[0].Digest, manifest.Members[0].Previous.ETag)
	exec("INSERT INTO af_meta_schema_family_publications (tenant_id,operation_id,root_id,plan_etag,root_draft_digest,manifest_json,ancestors_json,actor) VALUES (?,?,?,?,?,?,?,?)", f.tenant, manifest.OperationID, root.ID, strings.Repeat("a", 64), manifest.Members[0].Digest, string(rawManifest), "[]", "fixture")
	exec("INSERT INTO af_meta_tenant_guards (tenant_id,publication_id) VALUES (?,?) ON DUPLICATE KEY UPDATE publication_id=VALUES(publication_id)", f.tenant, manifest.OperationID)
	for _, path := range []string{"/metadata/admin/policy", "/metadata/admin/policy/publish"} {
		method, body := "PUT", any(targetPolicy)
		if strings.HasSuffix(path, "publish") {
			method, body = "POST", nil
		}
		response := f.request(method, path, &f.admin, policy.ETag, body)
		f.check(response, 409)
		if failure := groupDecode[c.Error](t, response); failure.Code != "field_retirement_in_progress" || strings.Contains(failure.Message, grand.ID) {
			t.Fatalf("in-flight family reference error: %+v", failure)
		}
	}
	// One rule on a different model can still reference the grandchild through
	// object match/value fields. It must not evade the member check.
	objectPolicy := c.PermissionPolicy{Rules: append([]c.PermissionRule(nil), policy.Current.Rules...)}
	objectPolicy.Rules = append(objectPolicy.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role, Effect: "allow", Operation: "instance.read", ResourceID: root.ID, ReadFields: []string{otherField}, RowFilter: &c.Expression{Op: "eq", Field: field, ValueRef: &c.PermissionValueRef{Source: "object", SchemaID: grand.ID, FieldID: field, MatchFieldID: otherField, MatchUserAttribute: "id"}}})
	response := f.request("PUT", "/metadata/admin/policy", &f.admin, policy.ETag, objectPolicy)
	f.check(response, 409)

	allowed := c.PermissionPolicy{Rules: append([]c.PermissionRule(nil), policy.Current.Rules...)}
	allowed.Rules = append(allowed.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role, Effect: "allow", Operation: "instance.read", ResourceID: grand.ID, ReadFields: []string{otherField}})
	response = f.request("PUT", "/metadata/admin/policy", &f.admin, policy.ETag, allowed)
	f.check(response, 200)
	policy = groupDecode[c.PolicyRecord](t, response)
	exec("UPDATE af_meta_publications SET status='prepare_failed' WHERE tenant_id=? AND id=?", f.tenant, manifest.OperationID)
	f.check(f.request("PUT", "/metadata/admin/policy", &f.admin, policy.ETag, targetPolicy), 409)
	exec("UPDATE af_meta_tenant_guards SET publication_id='' WHERE tenant_id=?", f.tenant)
	f.check(f.request("PUT", "/metadata/admin/policy", &f.admin, policy.ETag, targetPolicy), 200)
}
