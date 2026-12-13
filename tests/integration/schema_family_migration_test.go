package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Fail after Data has committed its actual result. This exercises lost
// receipts across real HTTPS, rather than replacing the storage operation.
type familyReceiptTransport struct {
	http.RoundTripper
	losePrepare, loseActivate atomic.Bool
}

func (f *familyReceiptTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := f.RoundTripper.RoundTrip(r)
	if err != nil || response.StatusCode != http.StatusOK {
		return response, err
	}
	lost := r.URL.Path == "/internal/schema-families/prepare" && f.losePrepare.CompareAndSwap(true, false) ||
		r.URL.Path == "/internal/schema-families/activate" && f.loseActivate.CompareAndSwap(true, false)
	if lost {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return nil, errors.New("fixture lost a committed family receipt")
	}
	return response, nil
}

func verifySchemaFamilyMigration(t *testing.T, ctx context.Context, me, de *sql.DB, faults *familyReceiptTransport,
	admin, foreign *publicSecurityHTTP, meta, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	code, added := c.NewID(), c.NewID()
	root := publish(c.Definition{Kind: c.KindSchema, Name: "族迁移基类", Schema: &c.Schema{Abstract: true, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: code, Name: "编号", DataType: "string", Required: true}}}})
	child := publish(c.Definition{Kind: c.KindSchema, Name: "族迁移子类", Schema: &c.Schema{BaseSchemaRef: &c.SchemaReference{ID: root.Definition.ID}, Mode: "schema_2_db", StorageLayout: "single"}})
	grand := publish(c.Definition{Kind: c.KindSchema, Name: "族迁移孙类", Schema: &c.Schema{BaseSchemaRef: &c.SchemaReference{ID: child.Definition.ID}, Mode: "schema_2_db", StorageLayout: "single"}})
	members := []c.CurrentDefinition{root, child, grand}
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "不完整继承族管理角色"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "family-limited", DisplayName: "继承族部分管理员", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	for _, model := range members[:2] {
		for _, operation := range []string{"definition.read", "definition.edit", "definition.publish"} {
			policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: operation, ResourceID: model.Definition.ID})
		}
	}
	policyHeaders := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
	admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": policyHeaders.Get("ETag")}, 200, nil)
	limited := login(tenant, "family-limited")
	limited.t = t
	rows := map[string]c.Instance{}
	for i, model := range members[1:] {
		var row c.Instance
		admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{code: raw("记录" + strconv.Itoa(i))}}, nil, 201, &row)
		rows[model.Definition.ID] = row
	}
	query := c.QuerySpec{From: c.Source{SchemaID: root.Definition.ID}, IncludeSubtypes: true, Select: []string{code}, Page: c.Page{Limit: 1}}
	var before c.QueryResult
	admin.request("POST", base+"/data/query", query, nil, 200, &before)
	if !before.HasMore {
		t.Fatal("fixture has no old continuation")
	}
	rootPath := meta + "/metadata/definitions/" + root.Definition.ID
	t.Log("family preview and per-member authorization")
	changed := root.Definition
	changed.Schema.Properties = append(append([]c.Property(nil), root.Definition.Schema.Properties...), c.Property{ID: added, Name: "默认精确值", DataType: "decimal", Precision: 24, Scale: 3, Required: true, Default: raw("9007199254740993.125")})
	changed.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "各类型编号唯一", Unique: true, FieldIDs: []string{code}}}
	draftHeaders := admin.request("PUT", rootPath+"/draft", changed, map[string]string{"If-Match": strconv.Quote(root.ETag)}, 200, nil)
	match := map[string]string{"If-Match": draftHeaders.Get("ETag")}
	admin.request("POST", rootPath+"/family-preview", nil, nil, 428, nil)
	foreign.request("POST", rootPath+"/family-preview", nil, match, 404, nil)
	var preview c.SchemaFamilyPreview
	admin.request("POST", rootPath+"/family-preview", nil, match, 200, &preview)
	if len(preview.Members) != 3 || preview.ETag == "" {
		t.Fatal("family preview omitted a descendant or plan evidence")
	}
	var hidden c.Error
	limited.request("GET", rootPath, nil, nil, 200, nil)
	limited.request("GET", meta+"/metadata/definitions/"+child.Definition.ID, nil, nil, 200, nil)
	limited.request("POST", rootPath+"/family-preview", nil, match, 403, &hidden)
	if hidden.Code != "schema_family_forbidden" || strings.Contains(hidden.Message, grand.Definition.Name) || strings.Contains(hidden.Message, grand.Definition.ID) {
		t.Fatal("partially authorized operator learned a hidden family member")
	}
	limited.request("POST", rootPath+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, match, 403, nil)
	// A descendant draft changes the admitted scope, even if the root is intact.
	childDraft := child.Definition
	childDraft.Description = "未解决的后代草稿"
	childHeaders := admin.request("PUT", meta+"/metadata/definitions/"+child.Definition.ID+"/draft", childDraft, map[string]string{"If-Match": strconv.Quote(child.ETag)}, 200, nil)
	admin.request("POST", rootPath+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, match, 409, nil)
	admin.request("DELETE", meta+"/metadata/definitions/"+child.Definition.ID+"/draft", nil, map[string]string{"If-Match": childHeaders.Get("ETag")}, 204, nil)
	admin.request("POST", rootPath+"/family-preview", nil, match, 200, &preview)
	faults.losePrepare.Store(true)
	t.Log("family committed prepare receipt loss")
	var interrupted struct {
		Publication c.SchemaFamilyPublication `json:"publication"`
	}
	admin.request("POST", rootPath+"/family-publish", c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, match, 503, &interrupted)
	operation := interrupted.Publication.ID
	if operation == "" || faults.losePrepare.Load() {
		t.Fatal("prepare loss did not preserve a recoverable operation")
	}
	operationPath := meta + "/metadata/schema-family-publications/" + operation
	resumeMatch := map[string]string{"If-Match": strconv.Quote(preview.ETag)}
	checkState := func(switched, ready bool) {
		t.Helper()
		for _, original := range members {
			var current c.CurrentDefinition
			admin.request("GET", meta+"/metadata/definitions/"+original.Definition.ID, nil, nil, 200, &current)
			if (current.ETag != original.ETag) != switched {
				t.Fatal("family current definitions were partially switched")
			}
			var status string
			if err := de.QueryRowContext(ctx, "SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=?", tenant, original.Definition.ID).Scan(&status); err != nil || (status == "ready") != ready {
				t.Fatalf("family gates opened inconsistently: %s, %v", status, err)
			}
		}
	}
	checkState(false, false)
	admin.request("POST", base+"/data/query", query, nil, 409, nil)
	// An audit failure must roll back every current definition, retaining Data's
	// prepared tables for forward recovery with the very same operation.
	trigger := "family_audit_" + strings.ReplaceAll(c.NewID(), "-", "")
	if _, err := me.ExecContext(ctx, "CREATE TRIGGER "+trigger+" BEFORE INSERT ON af_meta_outbox FOR EACH ROW BEGIN IF NEW.object_id='"+root.Definition.ID+"' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture family audit unavailable'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = me.Exec("DROP TRIGGER IF EXISTS " + trigger) })
	t.Log("family metadata audit rollback")
	admin.request("POST", operationPath+"/resume", nil, resumeMatch, 503, nil)
	checkState(false, false)
	if _, err := me.ExecContext(ctx, "DROP TRIGGER "+trigger); err != nil {
		t.Fatal(err)
	}
	faults.loseActivate.Store(true)
	t.Log("family committed activation receipt loss")
	admin.request("POST", operationPath+"/resume", nil, resumeMatch, 503, &interrupted)
	if faults.loseActivate.Load() {
		t.Fatal("activation receipt was not intercepted")
	}
	checkState(true, true)
	var completed c.SchemaFamilyPublication
	admin.request("GET", operationPath, nil, nil, 200, &completed)
	if completed.PlanETag != preview.ETag {
		t.Fatal("status lookup lost the original recovery plan ETag")
	}
	var denied struct {
		Publication c.SchemaFamilyPublication `json:"publication"`
	}
	t.Log("family denied recovery and original operation completion")
	limited.request("POST", operationPath+"/resume", nil, resumeMatch, 403, &denied)
	if denied.Publication.ID != operation || denied.Publication.PlanETag != preview.ETag || len(denied.Publication.Members) != 0 {
		t.Fatal("denied recovery lost its identity or disclosed member details")
	}
	admin.request("POST", operationPath+"/resume", nil, resumeMatch, 200, &completed)
	if completed.ID != operation || completed.Status != "succeeded" {
		t.Fatal("family did not complete the original operation")
	}
	query.Page.Cursor = before.NextCursor
	admin.request("POST", base+"/data/query", query, nil, 422, nil)
	query.Page = c.Page{Limit: 10}
	query.Select = append(query.Select, added)
	var after c.QueryResult
	admin.request("POST", base+"/data/query", query, nil, 200, &after)
	if len(after.Data) != 2 {
		t.Fatal("family migration changed concrete row membership")
	}
	for _, row := range after.Data {
		if string(row.Values[added]) != `"9007199254740993.125"` || row.ETag == rows[row.SchemaID].ETag {
			t.Fatal("family default or row ETag was not migrated")
		}
		var model c.CurrentDefinition
		admin.request("GET", meta+"/metadata/definitions/"+row.SchemaID, nil, nil, 200, &model)
		p, ok := findInheritedField(model.Definition.Schema.Properties, added)
		if !ok || p.InheritedFrom != root.Definition.ID {
			t.Fatal("family migration lost the original declaration identity")
		}
	}
	admin.request("POST", operationPath+"/resume", nil, resumeMatch, 200, nil)
	var replay c.QueryResult
	admin.request("POST", base+"/data/query", query, nil, 200, &replay)
	for i := range replay.Data {
		if replay.Data[i].ETag != after.Data[i].ETag {
			t.Fatal("completed family replay re-ran the backfill")
		}
	}
}
