package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyControlledDeletion(t *testing.T, ctx context.Context, admin, outsider *publicSecurityHTTP, db *sql.DB, base, tenant, password string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	var original c.PolicyRecord
	policies := base + "/metadata/admin/policy"
	admin.request("GET", policies, nil, nil, 200, &original)
	var roles []string
	for _, op := range []string{"definition.edit", "definition.publish"} {
		var role c.Role
		admin.request("POST", base+"/metadata/admin/roles", c.RoleInput{Name: op}, nil, 201, &role)
		roles = append(roles, role.ID)
		original.Current.Rules = append(original.Current.Rules, c.PermissionRule{
			ID: c.NewID(), RoleID: role.ID, Operation: op, Effect: "allow", ResourceID: "*",
		})
	}
	headers := admin.request("PUT", policies, original.Current, map[string]string{"If-Match": `"` + original.ETag + `"`}, 200, nil)
	admin.request("POST", policies+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	account := func(name string, roleIDs []string) (*publicSecurityHTTP, string) {
		var user c.User
		admin.request("POST", base+"/metadata/admin/users", c.UserInput{
			Username: name, DisplayName: name, Password: password, Enabled: true, RoleIDs: roleIDs,
		}, nil, 201, &user)
		client := login(tenant, name)
		client.t = t
		return client, user.ID
	}
	editor, _ := account("delete-editor", roles[:1])
	publisher, _ := account("delete-publisher", roles[1:])
	operator, operatorID := account("delete-operator", roles)
	var session c.Session
	admin.request("GET", base+"/metadata/auth/session", nil, nil, 200, &session)

	enum := publish(c.Definition{Kind: c.KindEnum, Name: "删除验收选项", Enum: &c.Enum{Values: []c.EnumValue{{Code: "a", Label: "选项"}}}})
	schema := publish(c.Definition{Kind: c.KindSchema, Name: "删除验收模型", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{Name: "选项", DataType: "string", EnumID: enum.Definition.ID}},
	}})
	link := publish(c.Definition{Kind: c.KindLink, Name: "删除验收关系", Link: &c.Link{
		SourceSchemaID: schema.Definition.ID, TargetSchemaID: schema.Definition.ID, Cardinality: "1:N", OnDelete: "restrict",
		ForwardName: "下级", ReverseName: "上级", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
	}})
	function := publish(c.Definition{Kind: c.KindFunction, Name: "删除验收函数", Function: &c.Callable{SideEffects: "none"}})
	action := publish(c.Definition{Kind: c.KindAction, Name: "删除验收动作", Action: &c.Callable{SideEffects: "none", FunctionID: function.Definition.ID}})
	for _, item := range []c.CurrentDefinition{action, function, link, schema, enum} {
		id := item.Definition.ID
		path := base + "/metadata/definitions/" + id
		match := map[string]string{"If-Match": `"` + item.ETag + `"`}
		admin.request("POST", path+"/disable", nil, match, 200, nil)
		for _, limited := range []*publicSecurityHTTP{editor, publisher} {
			limited.request("GET", path+"/delete-preview", nil, match, 403, nil)
			limited.request("DELETE", path, nil, match, 403, nil)
		}
		outsider.request("DELETE", path, nil, match, 404, nil)
		operator.request("GET", path+"/delete-preview", nil, match, 204, nil)
		operator.request("DELETE", path, nil, map[string]string{"If-Match": `"stale"`}, 412, nil)

		start, results := make(chan struct{}), make(chan int, 2)
		for _, caller := range []*publicSecurityHTTP{admin, operator} {
			req := caller.newRequest("DELETE", path, nil, match).WithContext(ctx)
			go func(client *http.Client, req *http.Request) {
				<-start
				resp, err := client.Do(req)
				if err != nil {
					results <- 0
					return
				}
				resp.Body.Close()
				results <- resp.StatusCode
			}(caller.client, req)
		}
		close(start)
		first, second := <-results, <-results
		if first != 204 || second != 204 {
			t.Fatalf("%s concurrent deletion returned %d and %d", item.Definition.Kind, first, second)
		}
		operator.request("DELETE", path, nil, match, 204, nil)
		editor.request("DELETE", path, nil, match, 403, nil)
		admin.request("GET", path, nil, nil, 404, nil)
		var count int
		var raw []byte
		err := db.QueryRowContext(ctx, `SELECT COUNT(*), MAX(payload) FROM af_meta_outbox
			WHERE tenant_id=? AND object_id=? AND event_type='definition.deleted'`, tenant, id).Scan(&count, &raw)
		var audit map[string]string
		if err != nil || count != 1 || json.Unmarshal(raw, &audit) != nil ||
			(audit["actor"] != session.User.ID && audit["actor"] != operatorID) ||
			audit["kind"] != string(item.Definition.Kind) || audit["digest"] != item.ETag {
			t.Fatalf("%s deletion did not retain a single matching audit event: count=%d err=%v", item.Definition.Kind, count, err)
		}
	}
}
