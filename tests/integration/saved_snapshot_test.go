package integration_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	data "github.com/wuhy80/AgentForge-Ontology/services/data"
)

func verifyTeamSnapshot(t *testing.T, ctx context.Context, cfg data.Config, admin, foreign *publicSecurityHTTP, meta, base, tenant, password string,
	login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	field, secret := c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "订阅验收", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: field, Name: "状态", DataType: "string"}, {ID: secret, Name: "附注", DataType: "string"},
	}}})
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "订阅读者"}, nil, 201, &role)
	users := make([]c.User, 2)
	for i, name := range []string{"snapshot-owner", "snapshot-reader"} {
		admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: name, DisplayName: name, Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, &users[i])
	}
	var group c.UserGroup
	members := c.UserGroupInput{Name: "订阅验收组", Enabled: true, UserIDs: []string{users[0].ID, users[1].ID}}
	admin.request("POST", meta+"/metadata/admin/user-groups", members, nil, 201, &group)
	id := model.Definition.ID
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "definition.read", ResourceID: id},
		c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.query", ResourceID: id, ReadFields: []string{field}, RowFilter: &c.Expression{Op: "eq", Field: field, Value: raw("可见")}})
	match := func(etag string) map[string]string { return map[string]string{"If-Match": `"` + etag + `"`} }
	head := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, match(policy.ETag), 200, &policy)
	admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": head.Get("ETag")}, 200, nil)
	owner, reader := login(tenant, users[0].Username), login(tenant, users[1].Username)
	owner.t, reader.t = t, t
	insert := func(value string) {
		admin.request("POST", base+"/data/schemas/"+id+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw(value), secret: raw("hidden")}}, nil, 201, nil)
	}
	insert("可见")
	insert("其他")
	input := c.SavedQueryInput{Name: "团队订阅", Source: c.SavedQuerySource{Kind: "visual"}, Query: c.QuerySpec{From: c.Source{SchemaID: id}, Select: []string{field}, Page: c.Page{Limit: 1}}}
	var saved c.SavedQuery
	owner.request("POST", base+"/data/saved-queries", input, nil, 201, &saved)
	path := base + "/data/saved-queries/" + saved.ID
	owner.request("PUT", path+"/sharing", c.SavedQuerySharing{GroupID: group.ID}, match(saved.ETag), 204, nil)
	reader.request("GET", path, nil, nil, 200, &saved)
	path += "/snapshot"
	config := c.SavedQuerySnapshotInput{IntervalMinutes: 1}
	var info c.SavedQuerySnapshot
	reader.request("POST", path, config, match(saved.ETag), 201, &info)
	if info.ID == "" || info.ResultRevision != 1 {
		t.Fatal("missing initial snapshot")
	}
	reader.request("POST", path, config, match(saved.ETag), 409, nil)
	checkRows := func(want int) {
		var out c.QueryResult
		reader.request("GET", path+"/result", nil, nil, 200, &out)
		if len(out.Data) != want || len(out.Fields) != 1 || out.HasMore {
			t.Fatalf("unexpected snapshot shape: %d", len(out.Data))
		}
		for _, r := range out.Data {
			if len(r.Values) != 1 || string(r.Values[field]) != `"可见"` {
				t.Fatal("snapshot included unauthorized fields or rows")
			}
		}
	}
	checkRows(1)
	foreign.request("GET", path+"/result", nil, nil, 404, nil)
	owner.request("GET", path+"/result", nil, nil, 404, nil)
	insert("可见")
	reader.request("GET", path+"/result", nil, nil, 409, nil)
	// Force only the isolated fixture's due time. Each run starts a fresh
	// worker, so it must recover the persisted subscription and arguments.
	refresh := func(revision int64) {
		t.Helper()
		_, err := cfg.Engine.DB().ExecContext(ctx, "UPDATE af_data_saved_query_snapshots SET due_at=UTC_TIMESTAMP(6) WHERE tenant_id=? AND config_id=?", tenant, info.ID)
		if err != nil {
			t.Fatal(err)
		}
		active, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); data.RunSavedSnapshotWorker(active, cfg) }()
		defer func() { stop(); <-done }()
		before := info.CheckedAt
		for end := time.Now().Add(15 * time.Second); time.Now().Before(end); {
			reader.request("GET", path, nil, nil, 200, &info)
			if info.CheckedAt.After(before) && info.ResultRevision == revision {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatal("subscription did not refresh as expected")
	}
	refresh(2)
	checkRows(2)
	refresh(2)
	reader.request("DELETE", path, nil, match("stale"), 412, nil)
	reader.request("DELETE", path, nil, match(info.ID), 204, nil)
	reader.request("GET", path+"/result", nil, nil, 404, nil)
	reader.request("POST", path, c.SavedQuerySnapshotInput{}, match(saved.ETag), 201, &info)
	members.UserIDs = []string{users[0].ID}
	admin.request("PUT", meta+"/metadata/admin/user-groups/"+group.ID, members, match(group.ETag), 200, nil)
	reader.request("GET", path+"/result", nil, nil, 401, nil)
	reader = login(tenant, users[1].Username)
	reader.request("GET", path+"/result", nil, nil, 403, nil)
	// Revocation with a new browser session still leaves the subscriber able
	// to discard their frozen configuration without receiving data or changes.
	reader.request("GET", path, nil, nil, 200, &info)
	if !info.Failed || info.ResultRevision != 0 {
		t.Fatal("revocation disclosed snapshot notifications")
	}
	reader.request("DELETE", path, nil, match(info.ID), 204, nil)
}
