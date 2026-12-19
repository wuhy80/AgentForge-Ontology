package integration_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Exercise the public session APIs only. The required declaration belongs to
// one Link, but the invariant applies to all live instances of its target.
func verifyRequiredOwner(t *testing.T, admin, outsider *publicSecurityHTTP, meta, data string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	wholeName, partName := c.NewID(), c.NewID()
	model := func(title, field string) string {
		return publish(c.Definition{Kind: c.KindSchema, Name: title, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{{ID: field, Name: "名称", DataType: "string", Required: true}}}}).Definition.ID
	}
	whole, part := model("装配总成", wholeName), model("装配部件", partName)
	relation := func(title string, required bool) c.CurrentDefinition {
		current := publish(c.Definition{Kind: c.KindLink, Name: title, Link: &c.Link{
			Composition: true, RequiredOwner: required, SourceSchemaID: whole, TargetSchemaID: part,
			ForwardName: "包含" + title, ReverseName: "所属" + title, Cardinality: "1:N", OnDelete: "restrict",
			StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
		if current.Status != "active" || current.Definition.Link == nil || !current.Definition.Link.Composition ||
			current.Definition.Link.RequiredOwner != required {
			t.Fatal("composition declaration changed during publication")
		}
		return current
	}
	other := relation("备用装配", false)
	required := relation("指定装配", true)
	first, second := required.Definition.ID, other.Definition.ID
	directory := func(both bool) {
		t.Helper()
		for schema, direction := range map[string]string{whole: "out", part: "in"} {
			var page struct {
				Data []struct {
					LinkRef                    struct{ ID string }
					Direction                  string
					Composition, RequiredOwner bool
				}
			}
			admin.request("GET", meta+"/metadata/schemas/"+schema+"/links", nil, nil, 200, &page)
			seen := map[string]bool{}
			for _, item := range page.Data {
				id := item.LinkRef.ID
				if seen[id] || !item.Composition || item.Direction != direction || item.RequiredOwner != (id == first || both) {
					t.Fatal("composition directory lost the direction or declaration scope")
				}
				seen[id] = true
			}
			if len(seen) != 2 || !seen[first] || !seen[second] {
				t.Fatal("missing composition navigation")
			}
		}
	}
	directory(false)
	objects := func(schema string) string { return data + "/data/schemas/" + schema + "/instances" }
	edges := func(link string) string { return data + "/data/links/" + link + "/instances" }
	match := func(tag string) map[string]string { return map[string]string{"If-Match": strconv.Quote(tag)} }
	values := func(field, label string) map[string]json.RawMessage {
		return map[string]json.RawMessage{field: raw(label)}
	}
	blockedCreate := func(user *publicSecurityHTTP) {
		t.Helper()
		var failure c.Error
		user.request("POST", objects(part), c.WriteRequest{IdempotencyKey: c.NewID(), Values: values(partName, "无归属")}, nil, 409, &failure)
		if failure.Code != "composition_required" {
			t.Fatalf("unexpected standalone create rejection: %s", failure.Code)
		}
	}
	blockedDetach := func(edge c.LinkInstance) {
		t.Helper()
		var failure c.Error
		admin.request("DELETE", edges(edge.LinkID)+"/"+edge.ID, nil, match(edge.ETag), 409, &failure)
		if failure.Code != "composition_required" {
			t.Fatalf("unexpected standalone detach rejection: %s", failure.Code)
		}
	}
	assertRows := func(schema, field string, ids ...string) {
		t.Helper()
		var result c.QueryResult
		admin.request("POST", data+"/data/query", c.QuerySpec{From: c.Source{SchemaID: schema}, Select: []string{field},
			Page: c.Page{Limit: 10}}, nil, 200, &result)
		if result.HasMore || len(result.Data) != len(ids) {
			t.Fatal("unexpected live rows after composition mutation")
		}
		expected := map[string]bool{}
		for _, id := range ids {
			expected[id] = true
		}
		for _, row := range result.Data {
			if !expected[row.ID] {
				t.Fatal("unexpected object identity")
			}
			delete(expected, row.ID)
		}
	}
	assertOwner := func(edge c.LinkInstance, absent string) {
		t.Helper()
		for _, link := range []string{edge.LinkID, absent} {
			var page struct {
				Data    []c.LinkInstance
				HasMore bool
			}
			admin.request("GET", edges(link)+"?direction=in&instanceId="+edge.TargetID+"&limit=2", nil, nil, 200, &page)
			if page.HasMore || link == absent && len(page.Data) != 0 || link == edge.LinkID &&
				(len(page.Data) != 1 || page.Data[0].ID != edge.ID || page.Data[0].ETag != edge.ETag ||
					page.Data[0].SourceID != edge.SourceID || page.Data[0].TargetID != edge.TargetID) {
				t.Fatal("unexpected ownership or changed edge after rollback/replay")
			}
		}
	}
	txURL := data + "/data/transactions"
	// Failure and success both have durable receipts. Check the original POST,
	// the status-only lookup and a second POST before changing the graph.
	run := func(user *publicSecurityHTTP, body c.WriteTransactionRequest, failure string) c.WriteTransactionResult {
		t.Helper()
		var original c.WriteTransactionResult
		for i, suffix := range []string{"", "/status", ""} {
			var result c.WriteTransactionResult
			user.request("POST", txURL+suffix, body, nil, 200, &result)
			if !result.Atomic || result.Replayed != (i != 0) {
				t.Fatal("unexpected composition transaction replay state")
			}
			if failure == "" {
				if !result.Committed || result.Status != "committed" || result.Error != nil ||
					len(result.Results) != len(body.Operations) || len(result.LinkResults) != len(body.Links) ||
					len(result.LinkDeleteResults) != len(body.LinkDeletes) {
					t.Fatal("composition transaction did not commit all operations")
				}
			} else if result.Committed || result.Status != "failed" || result.Error == nil || result.Error.Code != failure ||
				len(result.Results)+len(result.LinkResults)+len(result.LinkDeleteResults) != 0 {
				t.Fatalf("expected atomic failure %s without partial results", failure)
			}
			result.Replayed = false
			if i == 0 {
				original = result
			} else if !reflect.DeepEqual(result, original) {
				t.Fatal("composition transaction changed on replay")
			}
		}
		return original
	}

	blockedCreate(admin)
	outsider.request("POST", objects(part), c.WriteRequest{IdempotencyKey: c.NewID(), Values: values(partName, "跨租户")}, nil, 404, nil)
	create := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{
		{SchemaID: whole, Operation: "create", ClientKey: "whole", Values: values(wholeName, "总成甲")},
		{SchemaID: part, Operation: "create", ClientKey: "part", Values: values(partName, "部件甲")},
	}, Links: []c.TransactionLinkCreate{{LinkID: first, ClientKey: "ownership",
		Source: c.TransactionEndpoint{ClientKey: "whole"}, Target: c.TransactionEndpoint{ClientKey: "part"}}}}
	missing := create
	missing.IdempotencyKey = c.NewID()
	missing.Operations = append(missing.Operations, c.TransactionOperation{
		SchemaID: part, Operation: "create", ClientKey: "orphan", Values: values(partName, "漏绑定")})
	run(admin, missing, "composition_required")
	assertRows(whole, wholeName)
	assertRows(part, partName)
	created := run(admin, create, "")
	a, b, original := created.Results[0], created.Results[1], created.LinkResults[0].Instance
	if a.ID == "" || b.ID == "" || b.ETag == "" || original.LinkID != first || original.SourceID != a.ID ||
		original.TargetID != b.ID || original.ID == "" || original.ETag == "" {
		t.Fatal("new ownership does not reference the newly created objects")
	}
	changed := missing
	changed.IdempotencyKey = create.IdempotencyKey
	admin.request("POST", txURL, changed, nil, 409, nil)
	assertRows(whole, wholeName, a.ID)
	assertRows(part, partName, b.ID)
	blockedDetach(original)
	assertOwner(original, second)

	var next c.Instance
	admin.request("POST", objects(whole), c.WriteRequest{IdempotencyKey: c.NewID(), Values: values(wholeName, "总成乙")}, nil, 201, &next)
	restricted := requiredOwnerCreator(t, admin, meta, required.Definition.TenantID, whole, part)
	blockedCreate(restricted)
	denied := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: create.Operations[1:],
		Links: []c.TransactionLinkCreate{{LinkID: second, ClientKey: "forbidden", Source: c.TransactionEndpoint{ID: next.ID},
			Target: c.TransactionEndpoint{ClientKey: "part"}}}}
	run(restricted, denied, "forbidden")
	assertRows(part, partName, b.ID)
	restricted.request("DELETE", edges(first)+"/"+original.ID, nil, match(original.ETag), 403, nil)
	outsider.request("DELETE", edges(first)+"/"+original.ID, nil, match(original.ETag), 404, nil)
	deletion := func(edge c.LinkInstance) c.TransactionLinkDelete {
		return c.TransactionLinkDelete{ClientKey: "detach", LinkID: edge.LinkID, ID: edge.ID, IfMatch: strconv.Quote(edge.ETag)}
	}
	move := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), LinkDeletes: []c.TransactionLinkDelete{deletion(original)},
		Links: []c.TransactionLinkCreate{{LinkID: second, ClientKey: "reattach", Source: c.TransactionEndpoint{ID: next.ID},
			Target: c.TransactionEndpoint{ID: b.ID}}}}
	// A replacement attached to a different new part cannot satisfy the old part.
	wrong := denied
	wrong.IdempotencyKey = c.NewID()
	wrong.LinkDeletes = move.LinkDeletes
	run(admin, wrong, "composition_required")
	assertRows(part, partName, b.ID)
	assertOwner(original, second)
	moved := run(admin, move, "")
	current := moved.LinkResults[0].Instance
	if moved.LinkDeleteResults[0].Instance.ID != original.ID || current.LinkID != second || current.SourceID != next.ID ||
		current.TargetID != b.ID || current.ID == original.ID {
		t.Fatal("cross-Link transfer lost the original part")
	}
	blockedDetach(current)
	assertOwner(current, first)
	run(admin, c.WriteTransactionRequest{IdempotencyKey: c.NewID(), LinkDeletes: []c.TransactionLinkDelete{deletion(current)}}, "composition_required")
	assertOwner(current, first)
	remove := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), LinkDeletes: []c.TransactionLinkDelete{deletion(current)},
		Operations: []c.TransactionOperation{{SchemaID: part, Operation: "delete", ClientKey: "remove", ID: b.ID, IfMatch: strconv.Quote(b.ETag)}}}
	removed := run(admin, remove, "")
	if removed.Results[0].Outcome != "deleted" || removed.Results[0].ID != b.ID || removed.LinkDeleteResults[0].Instance.ID != current.ID {
		t.Fatal("deleting a part and its last edge returned inconsistent evidence")
	}
	assertRows(part, partName)
	assertRows(whole, wholeName, a.ID, next.ID)
	verifyOwnerActivation(t, admin, meta, data, required, other, a.ID, partName)
	directory(true)
	blockedCreate(admin)
}

// Grant endpoint visibility and part creation, deliberately omitting all Link
// mutations. An ownership requirement must never grant permission to attach.
func requiredOwnerCreator(t *testing.T, admin *publicSecurityHTTP, meta, tenant, whole, part string) *publicSecurityHTTP {
	t.Helper()
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "仅创建部件"}, nil, 201, &role)
	input := c.UserInput{Username: "composition-creator", DisplayName: "装配录入", Enabled: true,
		Password: "Aa1!" + c.NewID(), RoleIDs: []string{role.ID}}
	admin.request("POST", meta+"/metadata/admin/users", input, nil, 201, nil)
	var policy c.PolicyRecord
	path := meta + "/metadata/admin/policy"
	admin.request("GET", path, nil, nil, 200, &policy)
	for _, schema := range []string{whole, part} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, ResourceID: schema,
			Effect: "allow", Operation: "instance.read", ReadFields: []string{"*"}})
	}
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, ResourceID: part,
		Effect: "allow", Operation: "instance.create", WriteFields: []string{"*"}})
	h := admin.request("PUT", path, policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
	admin.request("POST", path+"/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
	user := &publicSecurityHTTP{t: t, client: admin.client}
	var session c.Session
	headers := user.request("POST", meta+"/metadata/auth/login", c.LoginRequest{
		Tenant: tenant, Username: input.Username, Password: input.Password}, nil, 200, &session)
	response := http.Response{Header: headers}
	user.cookies, user.csrf = response.Cookies(), session.CSRFToken
	return user
}

func verifyOwnerActivation(t *testing.T, admin *publicSecurityHTTP, meta, data string, required, other c.CurrentDefinition, wholeID, field string) {
	t.Helper()
	root := meta + "/metadata/definitions/"
	first, second := root+required.Definition.ID, root+other.Definition.ID
	match := func(tag string) map[string]string { return map[string]string{"If-Match": strconv.Quote(tag)} }
	setRequired := func(current c.CurrentDefinition, enabled bool) map[string]string {
		t.Helper()
		d := current.Definition
		link := *d.Link
		link.RequiredOwner = enabled
		d.Link = &link
		h := admin.request("PUT", root+d.ID+"/draft", d, match(current.ETag), 200, nil)
		return map[string]string{"If-Match": h.Get("ETag")}
	}
	read := func(path string, want bool) c.CurrentDefinition {
		t.Helper()
		var result c.CurrentDefinition
		admin.request("GET", path, nil, nil, 200, &result)
		if result.Status != "active" || result.Definition.Link == nil || result.Definition.Link.RequiredOwner != want {
			t.Fatal("unexpected active requiredOwner flag")
		}
		return result
	}
	// With both edge tables empty, disabling the only declaration releases
	// the model. A pre-existing optional Link can be tightened only after repair.
	admin.request("POST", first+"/disable", nil, match(required.ETag), 200, nil)
	instances := data + "/data/schemas/" + other.Definition.Link.TargetSchemaID + "/instances"
	var orphan c.Instance
	admin.request("POST", instances, c.WriteRequest{IdempotencyKey: c.NewID(),
		Values: map[string]json.RawMessage{field: raw("待装配")}}, nil, 201, &orphan)
	draft := setRequired(other, true)
	rejectOrphan := func(method, path string, headers map[string]string) {
		t.Helper()
		// Publication failures can carry a publication record and nested error.
		var rejected struct {
			Code  string
			Error c.Error
		}
		admin.request(method, path, nil, headers, 422, &rejected)
		if rejected.Code != "composition_orphans" && rejected.Error.Code != "composition_orphans" {
			t.Fatalf("unexpected orphan rejection: %s/%s", rejected.Code, rejected.Error.Code)
		}
	}
	rejectOrphan("POST", second+"/preview", draft)
	rejectOrphan("POST", second+"/publish", draft)
	if read(second, false).ETag != other.ETag {
		t.Fatal("failed activation changed the current definition")
	}
	rejectOrphan("GET", first+"/restore-preview", match(required.ETag))
	rejectOrphan("POST", first+"/restore", match(required.ETag))
	var repaired c.LinkInstance
	edges := data + "/data/links/" + other.Definition.ID + "/instances"
	admin.request("POST", edges, c.LinkWriteRequest{SourceID: wholeID, TargetID: orphan.ID}, nil, 201, &repaired)
	admin.request("GET", first+"/restore-preview", nil, match(required.ETag), 200, nil)
	admin.request("POST", first+"/restore", nil, match(required.ETag), 200, nil)
	read(first, true)
	admin.request("POST", second+"/preview", nil, draft, 200, nil)
	admin.request("POST", second+"/publish", nil, draft, 200, nil)
	enabled := read(second, true)
	if enabled.ETag == other.ETag {
		t.Fatal("tightening ownership did not change the definition revision")
	}
	// One active declaration still suffices after the other one is disabled.
	admin.request("POST", first+"/disable", nil, match(required.ETag), 200, nil)
	var failure c.Error
	admin.request("DELETE", edges+"/"+repaired.ID, nil, match(repaired.ETag), 409, &failure)
	if failure.Code != "composition_required" {
		t.Fatal("disabling one declaration released the remaining requirement")
	}
	admin.request("POST", first+"/restore", nil, match(required.ETag), 200, nil)
	loosen := setRequired(enabled, false)
	admin.request("POST", second+"/preview", nil, loosen, 422, nil)
	admin.request("POST", second+"/publish", nil, loosen, 422, nil)
	admin.request("DELETE", second+"/draft", nil, loosen, 204, nil)
	read(second, true)

	// Requiring the reverse direction would leave neither model as a root.
	reverse := c.Definition{Kind: c.KindLink, CategoryID: other.Definition.CategoryID, GroupID: other.Definition.GroupID,
		Name: "装配反向约束", Link: &c.Link{SourceSchemaID: other.Definition.Link.TargetSchemaID,
			TargetSchemaID: other.Definition.Link.SourceSchemaID, ForwardName: "反向包含", ReverseName: "反向所属",
			Cardinality: "1:N", RequiredOwner: true, OnDelete: "restrict",
			StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}}
	admin.request("POST", meta+"/metadata/definitions", reverse, nil, 422, nil)
	reverse.Link.Composition = true
	var candidate c.CurrentDefinition
	h := admin.request("POST", meta+"/metadata/definitions", reverse, nil, 201, &candidate)
	for _, phase := range []string{"/preview", "/publish"} {
		var blocked c.Error
		admin.request("POST", root+candidate.Definition.ID+phase, nil, map[string]string{"If-Match": h.Get("ETag")}, 422, &blocked)
		if blocked.Code != "composition_without_root" {
			t.Fatalf("unexpected rootless graph rejection: %s", blocked.Code)
		}
	}
}
