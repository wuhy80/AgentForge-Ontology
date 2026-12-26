package integration_test

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyPropertyFiles(t *testing.T, admin, foreign *publicSecurityHTTP, base, policyURL, tenant, roleID string, login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	title, field := c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "文件联调", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: title, Name: "标题", DataType: "string", Required: true},
			{ID: field, Name: "附件", DataType: "longtext", Nullable: true, FileKind: c.FilePropertyAttachment},
		},
	}})
	id := model.Definition.ID
	instances := base + "/data/schemas/" + id + "/instances"
	var row c.Instance
	admin.request("POST", instances, c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw("file")}}, nil, 201, &row)
	path := instances + "/" + row.ID + "/files/" + field
	readID, writeID := c.NewID(), c.NewID()
	grant := func(fields []string) *publicSecurityHTTP {
		t.Helper()
		var policy c.PolicyRecord
		admin.request("GET", policyURL, nil, nil, 200, &policy)
		rules := policy.Current.Rules[:0]
		for _, r := range policy.Current.Rules {
			if r.ID != readID && r.ID != writeID {
				rules = append(rules, r)
			}
		}
		policy.Current.Rules = append(rules,
			c.PermissionRule{ID: readID, RoleID: roleID, Effect: "allow", Operation: "instance.read", ResourceID: id, ReadFields: fields},
			c.PermissionRule{ID: writeID, RoleID: roleID, Effect: "allow", Operation: "instance.patch", ResourceID: id, WriteFields: fields},
		)
		h := admin.request("PUT", policyURL, policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
		admin.request("POST", policyURL+"/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
		admin = login(tenant, "admin")
		user := login(tenant, "workflow")
		admin.t, user.t = t, t
		return user
	}
	editor := grant([]string{field})
	body := []byte{0, 1, 255, 254, 2, 3}
	headers := map[string]string{"If-Match": strconv.Quote(row.ETag), "Content-Type": "application/octet-stream"}
	saved := editor.rawRequest("PUT", path+"?name=sample.bin", bytes.NewReader(body), headers, 204, nil)
	if saved.Get("ETag") == "" || saved.Get("ETag") == headers["If-Match"] {
		t.Fatal("file write did not renew row ETag")
	}
	editor.rawRequest("PUT", path+"?name=stale.bin", bytes.NewReader(body), headers, 412, nil)
	response, err := editor.client.Do(editor.newRequest("GET", path, nil, nil))
	if err != nil {
		t.Fatal("file download failed")
	}
	defer response.Body.Close()
	download, err := io.ReadAll(io.LimitReader(response.Body, int64(len(body)+1)))
	if err != nil || response.StatusCode != 200 || response.Header.Get("Cache-Control") != "no-store" || !bytes.Equal(download, body) {
		t.Fatal("file response did not match the committed attachment")
	}
	foreign.request("GET", path, nil, nil, 404, nil)
	restricted := grant([]string{title})
	restricted.request("GET", path, nil, nil, 404, nil)
	headers["If-Match"] = saved.Get("ETag")
	restricted.rawRequest("PUT", path+"?name=blocked.bin", bytes.NewReader(body), headers, 403, nil)
	restricted.request("DELETE", path, nil, headers, 403, nil)
	admin.request("DELETE", path, nil, headers, 204, nil)
	admin.request("GET", path, nil, nil, 404, nil)
}
