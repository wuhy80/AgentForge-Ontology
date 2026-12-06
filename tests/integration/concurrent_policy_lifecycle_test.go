package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyConcurrentPolicyLifecycle(t *testing.T, ctx context.Context, client *publicSecurityHTTP, db *sql.DB, base, dataURL, tenant string, publish func(c.Definition) c.CurrentDefinition) {
	model := func(name string) c.CurrentDefinition {
		return publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{
			Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: c.NewID(), Name: "名称", DataType: "string"}},
		}})
	}
	source, target := model("条件取值对象"), model("授权目标对象")
	query := c.QuerySpec{From: c.Source{SchemaID: source.Definition.ID}, Select: []string{source.Definition.Schema.Properties[0].ID}, Page: c.Page{Limit: 1}}
	path := base + "/metadata/definitions/" + source.Definition.ID
	policyPath := base + "/metadata/admin/policy"
	match := func(etag string) map[string]string { return map[string]string{"If-Match": `"` + etag + `"`} }
	sourceMatch := match(source.ETag)
	var policy c.PolicyRecord
	client.request("GET", policyPath, nil, nil, 200, &policy)
	var role c.Role
	client.request("POST", base+"/metadata/admin/roles", c.RoleInput{Name: "生命周期策略检查"}, nil, 201, &role)
	withRule := func(rule c.PermissionRule) c.PermissionPolicy {
		rule.ID, rule.RoleID, rule.Effect = c.NewID(), role.ID, "allow"
		return c.PermissionPolicy{Rules: append(append([]c.PermissionRule(nil), policy.Current.Rules...), rule)}
	}
	indirect := withRule(c.PermissionRule{ResourceID: target.Definition.ID, Operation: "instance.query", ReadFields: []string{"*"},
		RowFilter: &c.Expression{Field: target.Definition.Schema.Properties[0].ID, Op: "eq", ValueRef: &c.PermissionValueRef{
			Source: "object", SchemaID: source.Definition.ID, FieldID: source.Definition.Schema.Properties[0].ID, InstanceID: c.NewID(),
		}},
	})
	client.request("GET", path+"/disable-preview", nil, sourceMatch, 200, nil)
	var draft c.PolicyRecord
	client.request("PUT", policyPath, indirect, match(policy.ETag), 200, &draft)
	var failure c.Error
	client.request("POST", path+"/disable", nil, sourceMatch, 409, &failure)
	if failure.Code != "definition_policy_in_use" {
		t.Fatal("disable ignored a policy saved after preview")
	}
	checkStoragePreview(t, client, path, source, "active", "ready")
	client.request("POST", dataURL+"/data/query", query, nil, 200, nil)
	client.request("DELETE", policyPath+"/draft", nil, match(draft.ETag), 200, &policy)

	type reply struct {
		status int
		code   string
	}
	start := func(method, route string, body any, headers map[string]string) <-chan reply {
		t.Helper()
		var raw []byte
		if body != nil {
			var err error
			if raw, err = json.Marshal(body); err != nil {
				t.Fatal(err)
			}
		}
		req := client.newRequest(method, route, bytes.NewReader(raw), headers).WithContext(ctx)
		done := make(chan reply, 1)
		go func() {
			res, err := client.client.Do(req)
			if err != nil {
				done <- reply{}
				return
			}
			defer res.Body.Close()
			var failure c.Error
			if res.StatusCode >= 400 {
				_ = json.NewDecoder(res.Body).Decode(&failure)
			}
			done <- reply{status: res.StatusCode, code: failure.Code}
		}()
		return done
	}
	// Pin the same gate as a Data writer. Once a second Data connection is in
	// use, Metadata has completed its first policy check and is draining Data.
	overlap := func(method, route string, status int, policyMethod, policyRoute string, body any, want reply) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var gate string
		if err := tx.QueryRowContext(ctx, "SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=? FOR UPDATE", tenant, source.Definition.ID).Scan(&gate); err != nil {
			t.Fatal(err)
		}
		lifecycle := start(method, route, nil, sourceMatch)
		for deadline := time.Now().Add(4 * time.Second); db.Stats().InUse < 2; {
			select {
			case got := <-lifecycle:
				t.Fatalf("lifecycle returned before draining Data: %+v", got)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("lifecycle did not reach the isolated Data gate")
			}
			time.Sleep(5 * time.Millisecond)
		}
		writer := start(policyMethod, policyRoute, body, match(policy.ETag))
		select {
		case got := <-writer:
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			outcome := <-lifecycle
			if err := db.QueryRowContext(ctx, "SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=?", tenant, source.Definition.ID).Scan(&gate); err != nil {
				t.Fatal(err)
			}
			t.Fatalf("policy write finished while lifecycle was draining Data: policy=%+v lifecycle=%+v storage=%s", got, outcome, gate)
		case <-time.After(200 * time.Millisecond):
		}
		// This read needs a shared identity lock. A waiting policy writer must
		// leave identity available while the business transaction drains.
		client.request("GET", policyPath, nil, nil, http.StatusOK, nil)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := <-lifecycle; got.status != status {
			t.Fatalf("lifecycle returned %+v, want %d", got, status)
		}
		if got := <-writer; got != want {
			t.Fatalf("policy write returned %+v, want %+v", got, want)
		}
	}
	overlap("POST", path+"/disable", 200, "PUT", policyPath, indirect, reply{422, "invalid_context_source"})
	checkStoragePreview(t, client, path, source, "disabled", "lifecycle_paused")
	client.request("POST", dataURL+"/data/query", query, nil, 409, nil)
	// An unrelated draft can still publish normally after the model restores.
	client.request("PUT", policyPath, policy.Current, match(policy.ETag), 200, &draft)
	policy = draft
	overlap("POST", path+"/restore", 200, "POST", policyPath+"/publish", nil, reply{status: 200})
	checkStoragePreview(t, client, path, source, "active", "ready")
	client.request("POST", dataURL+"/data/query", query, nil, 200, nil)
	var published c.PolicyRecord
	client.request("GET", policyPath, nil, nil, 200, &published)
	if published.Draft != nil || published.State == draft.State {
		t.Fatal("policy publication after restore did not commit")
	}
	policy = published
	client.request("POST", path+"/disable", nil, sourceMatch, 200, nil)
	client.request("GET", path+"/delete-preview", nil, sourceMatch, 204, nil)
	management := withRule(c.PermissionRule{ResourceID: source.Definition.ID, Operation: "definition.read"})
	overlap("DELETE", path, 204, "PUT", policyPath, management, reply{422, "invalid_policy_resource"})
	client.request("GET", path, nil, nil, 404, nil)
	var retained c.PolicyRecord
	client.request("GET", policyPath, nil, nil, 200, &retained)
	if retained.ETag != policy.ETag || retained.Draft != nil {
		t.Fatal("declined policy edit changed the policy")
	}
}
