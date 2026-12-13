package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifySchemaFamilyReparent(t *testing.T, ctx context.Context, me, de *sql.DB, faults *familyReceiptTransport, admin *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	oldText, oldAmount, gone, local, added := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	oldParent := publish(c.Definition{Kind: c.KindSchema, Name: "换父旧分支", Schema: &c.Schema{Abstract: true, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: oldText, Name: "原分支说明", DataType: "string", Nullable: true}, {ID: oldAmount, Name: "原分支精确金额", DataType: "decimal", Precision: 30, Scale: 3, Nullable: true}, {ID: gone, Name: "原分支已退役列", DataType: "string", Nullable: true, Deprecated: true}}, Indexes: []c.Index{{ID: c.NewID(), Name: "原分支索引", FieldIDs: []string{oldText}}}}})
	// Establish a genuine prior physical removal before any subtype exists.
	removed := oldParent.Definition
	schema := *oldParent.Definition.Schema
	schema.Properties = append([]c.Property(nil), schema.Properties[:2]...)
	schema.DroppedFieldIDs = []string{gone}
	removed.Schema = &schema
	oldPath := meta + "/metadata/definitions/" + oldParent.Definition.ID
	headers := admin.request("PUT", oldPath+"/draft", removed, map[string]string{"If-Match": strconv.Quote(oldParent.ETag)}, 200, nil)
	admin.request("POST", oldPath+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	oldParent = c.CurrentDefinition{}
	admin.request("GET", oldPath, nil, nil, 200, &oldParent)
	newParent := publish(c.Definition{Kind: c.KindSchema, Name: "换父新分支", Schema: &c.Schema{Abstract: true, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: added, Name: "新分支默认", DataType: "string", Required: true, Default: raw("新父默认值")}}, Indexes: []c.Index{{ID: c.NewID(), Name: "新分支索引", FieldIDs: []string{added}}}}})
	root := publish(c.Definition{Kind: c.KindSchema, Name: "换父移动根", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: oldParent.Definition.ID}, Properties: []c.Property{{ID: local, Name: "本地内容", DataType: "string", Nullable: true}}}})
	child := publish(c.Definition{Kind: c.KindSchema, Name: "换父移动子", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: root.Definition.ID}}})
	grand := publish(c.Definition{Kind: c.KindSchema, Name: "换父移动孙", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: child.Definition.ID}}})
	models := []c.CurrentDefinition{root, child, grand}
	rows := map[string]c.Instance{}
	for i, model := range models {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{oldText: raw("原分支中文🙂" + strconv.Itoa(i)), oldAmount: raw("9007199254740993.001"), local: raw("本地独立值" + strconv.Itoa(i))}}, nil, 201, &row)
		rows[model.Definition.ID] = row
	}
	oldQuery := c.QuerySpec{From: c.Source{SchemaID: oldParent.Definition.ID}, IncludeSubtypes: true, Select: []string{oldText}, Page: c.Page{Limit: 1}}
	var before c.QueryResult
	admin.request("POST", base+"/data/query", oldQuery, nil, 200, &before)
	if !before.HasMore {
		t.Fatal("reparent fixture needs old branch continuation")
	}
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "换父祖先授权测试"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "family-reparent-limited", DisplayName: "换父管理员", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	for _, model := range models {
		for _, op := range []string{"definition.read", "definition.edit", "definition.publish"} {
			policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: model.Definition.ID})
		}
	}
	oldGrant := c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "definition.read", ResourceID: oldParent.Definition.ID}
	newGrant := c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "definition.read", ResourceID: newParent.Definition.ID}
	policy.Current.Rules = append(policy.Current.Rules, oldGrant)
	publishPolicy := func(record c.PolicyRecord) {
		t.Helper()
		h := admin.request("PUT", meta+"/metadata/admin/policy", record.Current, map[string]string{"If-Match": strconv.Quote(record.ETag)}, 200, nil)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
	}
	publishPolicy(policy)
	path := meta + "/metadata/definitions/" + root.Definition.ID
	candidate := root.Definition
	schema = *root.Definition.Schema
	schema.BaseSchemaRef = &c.SchemaReference{ID: newParent.Definition.ID}
	schema.AncestorIDs, schema.InheritedDroppedFields, schema.RetainedDeclarations, schema.Properties, schema.Indexes = nil, nil, nil, nil, nil
	for _, property := range root.Definition.Schema.Properties {
		if property.InheritedFrom == "" {
			schema.Properties = append(schema.Properties, property)
		}
	}
	candidate.Schema = &schema
	headers = admin.request("PUT", path+"/draft", candidate, map[string]string{"If-Match": strconv.Quote(root.ETag)}, 200, nil)
	match := map[string]string{"If-Match": headers.Get("ETag")}
	limited := login(tenant, "family-reparent-limited")
	limited.t = t
	limited.request("POST", path+"/family-preview", nil, match, 403, nil)
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	policy.Current.Rules = append(policy.Current.Rules, newGrant)
	publishPolicy(policy)
	limited = login(tenant, "family-reparent-limited")
	limited.t = t
	var preview c.SchemaFamilyPreview
	limited.request("POST", path+"/family-preview", nil, match, 200, &preview)
	if preview.ChangeKind != c.SchemaFamilyReparentV1 || len(preview.Members) != 3 || len(preview.Ancestors) != 2 {
		t.Fatal("reparent did not expose complete authorized subtree/ancestor context")
	}
	for _, ancestor := range preview.Ancestors {
		if ancestor.Role != "old-ancestor" && ancestor.Role != "new-ancestor" {
			t.Fatal("wrong ancestor role")
		}
	}
	faults.losePrepare.Store(true)
	var failed struct {
		Publication c.SchemaFamilyPublication `json:"publication"`
	}
	admin.request("POST", path+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, match, 503, &failed)
	if failed.Publication.ID == "" {
		t.Fatal("lost actual Data reparent preparation receipt lost recovery identity")
	}
	for _, ancestor := range []c.CurrentDefinition{oldParent, newParent} {
		var status, reserved string
		if err := de.QueryRowContext(ctx, "SELECT g.status,m.family_operation_id FROM af_data_gates g JOIN af_data_schema_family_members m ON m.tenant_id=g.tenant_id AND m.definition_id=g.definition_id WHERE g.tenant_id=? AND g.definition_id=?", tenant, ancestor.Definition.ID).Scan(&status, &reserved); err != nil || status != "ready" || reserved != failed.Publication.ID {
			t.Fatal("ancestor structural reservation did not survive real lost receipt", err)
		}
	}
	for _, model := range models {
		var current c.CurrentDefinition
		admin.request("GET", meta+"/metadata/definitions/"+model.Definition.ID, nil, nil, 200, &current)
		if current.ETag != model.ETag {
			t.Fatal("unacknowledged prepare partially switched metadata")
		}
	}
	// Policies may revoke management grants while the original family intent is
	// active. Recovery must reauthorize both ancestor chains, not only members.
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	policy.Current.Rules = slices.DeleteFunc(policy.Current.Rules, func(rule c.PermissionRule) bool { return rule.ID == oldGrant.ID })
	publishPolicy(policy)
	limited = login(tenant, "family-reparent-limited")
	limited.t = t
	op := meta + "/metadata/schema-family-publications/" + failed.Publication.ID + "/resume"
	opMatch := map[string]string{"If-Match": strconv.Quote(preview.ETag)}
	var redacted struct {
		Publication c.SchemaFamilyPublication `json:"publication"`
	}
	limited.request("POST", op, nil, opMatch, 403, &redacted)
	if len(redacted.Publication.Members) != 0 || len(redacted.Publication.Ancestors) != 0 || redacted.Publication.ID != failed.Publication.ID {
		t.Fatal("revoked reparent recovery disclosed ancestor names or lost identity")
	}
	trigger := "integration_reparent_audit_" + strings.ReplaceAll(c.NewID(), "-", "")
	if _, err := me.ExecContext(ctx, fmt.Sprintf("CREATE TRIGGER `%s` BEFORE INSERT ON af_meta_outbox FOR EACH ROW BEGIN IF NEW.tenant_id='%s' AND NEW.object_id='%s' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='reparent audit fault'; END IF; END", trigger, tenant, grand.Definition.ID)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = me.ExecContext(context.Background(), "DROP TRIGGER IF EXISTS `"+trigger+"`") })
	admin.request("POST", op, nil, opMatch, 503, nil)
	for _, model := range models {
		var current c.CurrentDefinition
		admin.request("GET", meta+"/metadata/definitions/"+model.Definition.ID, nil, nil, 200, &current)
		if current.ETag != model.ETag {
			t.Fatal("failed audit partially switched reparented subtree")
		}
	}
	if _, err := me.ExecContext(ctx, "DROP TRIGGER `"+trigger+"`"); err != nil {
		t.Fatal(err)
	}
	faults.loseActivate.Store(true)
	admin.request("POST", op, nil, opMatch, 503, nil)
	admin.request("POST", op, nil, opMatch, 200, nil)
	for _, model := range models {
		var current c.CurrentDefinition
		admin.request("GET", meta+"/metadata/definitions/"+model.Definition.ID, nil, nil, 200, &current)
		if len(current.Definition.Schema.RetainedDeclarations) != 4 || !slices.Contains(current.Definition.Schema.AncestorIDs, newParent.Definition.ID) || slices.Contains(current.Definition.Schema.AncestorIDs, oldParent.Definition.ID) {
			t.Fatal("new branch lost historical declaration/marker or wrong ancestry")
		}
		for _, mark := range current.Definition.Schema.RetainedDeclarations {
			if mark.DeclaredBy != oldParent.Definition.ID || mark.RetainedBy != root.Definition.ID {
				t.Fatal("retained declaration lost original owner")
			}
		}
		before := rows[model.Definition.ID]
		var after c.Instance
		admin.request("GET", base+"/data/schemas/"+model.Definition.ID+"/instances/"+before.ID, nil, nil, 200, &after)
		if after.ETag == before.ETag || string(after.Values[oldText]) != string(before.Values[oldText]) || string(after.Values[oldAmount]) != string(before.Values[oldAmount]) || string(after.Values[local]) != string(before.Values[local]) || string(after.Values[added]) != `"新父默认值"` {
			t.Fatal("reparent changed original values, exact precision, local identity or new default")
		}
		rows[model.Definition.ID] = after
		var history c.RecordHistoryPage
		admin.request("GET", base+"/data/schemas/"+model.Definition.ID+"/instances/"+after.ID+"/history", nil, nil, 200, &history)
		if len(history.Data) != 1 {
			t.Fatal("schema reparent fabricated or erased business history")
		}
		if model.Definition.ID == root.Definition.ID {
			root = current
		}
	}
	admin.request("POST", op, nil, opMatch, 200, nil)
	for schema, before := range rows {
		var after c.Instance
		admin.request("GET", base+"/data/schemas/"+schema+"/instances/"+before.ID, nil, nil, 200, &after)
		if after.ETag != before.ETag {
			t.Fatal("reparent replay rotated ETags twice")
		}
	}
	oldQuery.Page.Cursor = before.NextCursor
	admin.request("POST", base+"/data/query", oldQuery, nil, 422, nil)
	oldQuery.Page.Cursor, oldQuery.Page.Limit = "", 10
	var oldRows c.QueryResult
	admin.request("POST", base+"/data/query", oldQuery, nil, 200, &oldRows)
	if len(oldRows.Data) != 0 {
		t.Fatal("old branch still exposed moved instances")
	}
	var newRows c.QueryResult
	admin.request("POST", base+"/data/query", c.QuerySpec{From: c.Source{SchemaID: newParent.Definition.ID}, IncludeSubtypes: true, Select: []string{added}, Page: c.Page{Limit: 10}}, nil, 200, &newRows)
	if len(newRows.Data) != 3 {
		t.Fatal("new branch did not discover the three existing identities")
	}
	fresh := publish(c.Definition{Kind: c.KindSchema, Name: "换父后新子类", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: root.Definition.ID}}})
	if len(fresh.Definition.Schema.RetainedDeclarations) != 4 {
		t.Fatal("new descendant did not inherit historical reservations")
	}
	bad := fresh.Definition
	badSchema := *fresh.Definition.Schema
	badSchema.Properties = append(append([]c.Property(nil), badSchema.Properties...), c.Property{ID: gone, Name: "不能复活旧父删除列", DataType: "string", Nullable: true})
	bad.Schema = &badSchema
	admin.request("PUT", meta+"/metadata/definitions/"+fresh.Definition.ID+"/draft", bad, map[string]string{"If-Match": strconv.Quote(fresh.ETag)}, 422, nil)
}
