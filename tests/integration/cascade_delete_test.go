package integration_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Keep the confirmation in memory. Never include a response, request body,
// business value or decoder error in diagnostics.
func cascadePreview(t *testing.T, user *publicSecurityHTTP, path string, match map[string]string, expected []c.CascadeDeleteNode) c.CascadeDeleteRequest {
	t.Helper()
	start := time.Now()
	var wire json.RawMessage
	user.request("POST", path+"/preview", struct{}{}, match, 200, &wire)
	var preview c.CascadeDeletePreview
	decoder := json.NewDecoder(bytes.NewReader(wire))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&preview) != nil || preview.Confirmation == "" || preview.ObjectCount != len(expected) ||
		preview.LinkCount != len(expected)-1 || len(preview.Objects) != len(expected) {
		t.Fatal("invalid cascade preview shape, counts or confirmation")
	}
	expires, err := time.Parse(time.RFC3339, preview.ExpiresAt)
	if err != nil || expires.Before(start.Add(5*time.Minute-2*time.Second)) || expires.After(time.Now().Add(5*time.Minute+2*time.Second)) {
		t.Fatal("cascade confirmation did not have a five-minute lifetime")
	}
	var fields struct{ Objects []map[string]json.RawMessage }
	if json.Unmarshal(wire, &fields) != nil || len(fields.Objects[0]) != 3 {
		t.Fatal("cascade root must omit incoming relation and parent fields")
	}
	// Sibling order is unspecified. Every parent must precede its children.
	remaining := make(map[c.CascadeDeleteNode]bool)
	for _, node := range expected {
		remaining[node] = true
	}
	depth := 0
	for i, node := range preview.Objects {
		if node.Depth < depth || !remaining[node] || fields.Objects[i]["depth"] == nil {
			t.Fatal("cascade preview did not preserve breadth-first identities and incoming edges")
		}
		depth = node.Depth
		delete(remaining, node)
	}
	if len(remaining) != 0 || preview.MaxDepth != depth {
		t.Fatal("incomplete cascade preview")
	}
	return c.CascadeDeleteRequest{IdempotencyKey: c.NewID(), Confirmation: preview.Confirmation}
}

// A rejected execution may be a durable failed result or an HTTP preflight
// rejection. Neither may disclose a partial plan, confirmation or counts.
func cascadeRejected(t *testing.T, user *publicSecurityHTTP, path string, body any, match map[string]string, statuses []int, hidden ...string) {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal("encode cascade request")
	}
	resp, err := user.client.Do(user.newRequest(http.MethodPost, path, bytes.NewReader(payload), match))
	if err != nil {
		t.Fatal("cascade request transport failed")
	}
	defer resp.Body.Close()
	wire, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil || !slices.Contains(statuses, resp.StatusCode) || !json.Valid(wire) ||
		!bytes.Contains([]byte(resp.Header.Get("Cache-Control")), []byte("no-store")) {
		t.Fatalf("unexpected cascade rejection response (HTTP %d)", resp.StatusCode)
	}
	for _, field := range []string{"objects", "confirmation", "values", "parentId", "edgeId", "maxDepth"} {
		if bytes.Contains(wire, []byte(strconv.Quote(field))) {
			t.Fatal("cascade rejection disclosed plan fields")
		}
	}
	for _, value := range hidden {
		if value != "" && bytes.Contains(wire, []byte(value)) {
			t.Fatal("cascade rejection disclosed protected data")
		}
	}
	var result c.CascadeDeleteResult
	if json.Unmarshal(wire, &result) != nil || result.Committed || result.LinkCount != 0 || result.ObjectCount != 0 ||
		resp.StatusCode == 200 && (result.Status != "failed" || result.Error == nil || result.Error.Code == "") {
		t.Fatal("cascade rejection included a success result or partial counts")
	}
}

func verifyCascadeDelete(t *testing.T, admin, foreign *publicSecurityHTTP, meta, data, tenant, password string,
	login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	nodeName, leafName := c.NewID(), c.NewID()
	model := func(name, field string) string {
		return publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{{ID: field, Name: "标记", DataType: "string", Required: true}}}}).Definition.ID
	}
	nodes, leaves := model("级联目录", nodeName), model("级联附件项", leafName)
	relation := func(title, target string, composition, cascade, required bool) c.CurrentDefinition {
		t.Helper()
		current := publish(c.Definition{Kind: c.KindLink, Name: title, Link: &c.Link{SourceSchemaID: nodes, TargetSchemaID: target,
			ForwardName: "包含" + title, ReverseName: "所属" + title, Composition: composition, CascadeDeleteParts: cascade,
			RequiredOwner: required, Cardinality: "1:N", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
		l := current.Definition.Link
		if current.Status != "active" || l == nil || l.CascadeDeleteParts != cascade || l.RequiredOwner != required ||
			l.Composition != composition || l.OnDelete != "restrict" {
			t.Fatal("cascade definition did not survive publication")
		}
		return current
	}
	tree := relation("级联子目录", nodes, true, true, false)
	files := relation("级联明细", leaves, true, true, true)
	disabled := relation("保留目录", nodes, true, false, false)
	plain := relation("目录普通引用", leaves, false, false, false)
	trunk, detail := tree.Definition.ID, files.Definition.ID
	verifyCascadeDirectory(t, admin, meta, nodes, leaves, tree, files, disabled, plain)

	objects := func(schema string) string { return data + "/data/schemas/" + schema + "/instances" }
	edges := func(link string) string { return data + "/data/links/" + link + "/instances" }
	match := func(etag string) map[string]string { return map[string]string{"If-Match": strconv.Quote(etag)} }
	create := func(value string) c.Instance {
		t.Helper()
		var out c.Instance
		admin.request("POST", objects(nodes), c.WriteRequest{IdempotencyKey: c.NewID(),
			Values: map[string]json.RawMessage{nodeName: raw(value)}}, nil, 201, &out)
		return out
	}
	attach := func(link, source, target string) c.LinkInstance {
		t.Helper()
		var out c.LinkInstance
		admin.request("POST", edges(link), c.LinkWriteRequest{SourceID: source, TargetID: target}, nil, 201, &out)
		return out
	}
	detach := func(edge c.LinkInstance) {
		t.Helper()
		admin.request("DELETE", edges(edge.LinkID)+"/"+edge.ID, nil, match(edge.ETag), 204, nil)
	}
	root, branch, sibling := create("root"), create("branch"), create("sibling")
	outside, spare := create("outside"), create("spare")
	first := attach(trunk, root.ID, branch.ID)
	second := attach(trunk, root.ID, sibling.ID)
	var created c.WriteTransactionResult
	admin.request("POST", data+"/data/transactions", c.WriteTransactionRequest{IdempotencyKey: c.NewID(),
		Operations: []c.TransactionOperation{{Operation: "create", SchemaID: leaves, ClientKey: "leaf",
			Values: map[string]json.RawMessage{leafName: raw("private-leaf")}}},
		Links: []c.TransactionLinkCreate{{ClientKey: "edge", LinkID: detail, Source: c.TransactionEndpoint{ID: branch.ID},
			Target: c.TransactionEndpoint{ClientKey: "leaf"}}}}, nil, 200, &created)
	if !created.Committed || len(created.Results) != 1 || len(created.LinkResults) != 1 {
		t.Fatal("create required part and relationship")
	}
	leaf, last := created.Results[0], created.LinkResults[0].Instance
	want := []c.CascadeDeleteNode{
		{SchemaID: nodes, ID: root.ID},
		{SchemaID: nodes, ID: branch.ID, ParentSchemaID: nodes, ParentID: root.ID, LinkID: trunk, EdgeID: first.ID, Depth: 1},
		{SchemaID: nodes, ID: sibling.ID, ParentSchemaID: nodes, ParentID: root.ID, LinkID: trunk, EdgeID: second.ID, Depth: 1},
		{SchemaID: leaves, ID: leaf.ID, ParentSchemaID: nodes, ParentID: branch.ID, LinkID: detail, EdgeID: last.ID, Depth: 2},
	}
	checkTree := func(deleted bool) {
		t.Helper()
		for _, node := range want {
			path := objects(node.SchemaID) + "/" + node.ID
			if deleted {
				admin.request("GET", path, nil, nil, 404, nil)
				continue
			}
			var item c.Instance
			admin.request("GET", path, nil, nil, 200, &item)
			if item.ID != node.ID || item.SchemaID != node.SchemaID {
				t.Fatal("unexpected instance after cascade preview or rejection")
			}
			if node.Depth == 0 {
				continue
			}
			var page struct{ Data []c.LinkInstance }
			admin.request("GET", edges(node.LinkID)+"?direction=in&instanceId="+node.ID+"&limit=2", nil, nil, 200, &page)
			if len(page.Data) != 1 || page.Data[0].ID != node.EdgeID || page.Data[0].SourceID != node.ParentID {
				t.Fatal("cascade preview or rejection changed ownership")
			}
		}
	}
	base := objects(nodes) + "/" + root.ID
	path := base + "/cascade-delete"
	headers := match(root.ETag)
	preview := func() c.CascadeDeleteRequest { return cascadePreview(t, admin, path, headers, want) }
	empty := struct{}{}
	admin.request("DELETE", base, nil, headers, 409, nil)
	admin.request("POST", objects(nodes)+"/"+branch.ID+"/cascade-delete/preview", empty, match(branch.ETag), 409, nil)
	admin.request("POST", objects(nodes)+"/"+outside.ID+"/cascade-delete/preview", empty, match(outside.ETag), 409, nil)
	admin.request("POST", path+"/preview", empty, match(c.NewID()), 412, nil)
	admin.request("POST", path+"/preview", empty, map[string]string{"If-Match": "W/" + strconv.Quote(root.ETag)}, 428, nil)
	foreign.request("POST", path+"/preview", empty, headers, 404, nil)
	blocker := attach(disabled.Definition.ID, branch.ID, spare.ID)
	admin.request("POST", path+"/preview", empty, headers, 409, nil)
	detach(blocker)
	blocker = attach(plain.Definition.ID, outside.ID, leaf.ID)
	admin.request("POST", path+"/preview", empty, headers, 409, nil)
	detach(blocker)

	stale := preview()
	var revised c.Instance
	admin.request("PATCH", base, c.WriteRequest{Values: map[string]json.RawMessage{nodeName: raw("revised-root")}}, headers, 200, &revised)
	if revised.ID != root.ID || revised.ETag == "" || revised.ETag == root.ETag {
		t.Fatal("root revision did not advance")
	}
	admin.request("POST", path+"/preview", empty, headers, 412, nil)
	admin.request("POST", path, stale, headers, 412, nil)
	headers = match(revised.ETag)
	old := preview()
	checkTree(false)
	extra := attach(trunk, branch.ID, spare.ID)
	cascadeRejected(t, admin, path, old, headers, []int{409, 412, 200})
	checkTree(false)
	expanded := append(slices.Clone(want), c.CascadeDeleteNode{SchemaID: nodes, ID: spare.ID, ParentSchemaID: nodes,
		ParentID: branch.ID, LinkID: trunk, EdgeID: extra.ID, Depth: 2})
	wider := cascadePreview(t, admin, path, headers, expanded)
	detach(extra)
	cascadeRejected(t, admin, path, wider, headers, []int{409, 412, 200})
	checkTree(false)
	verifyCascadePermissions(t, admin, meta, tenant, password, login, path, headers, want, leafName)
	checkTree(false)

	request := preview()
	for _, suffix := range []string{"/preview", "", "/status"} {
		var input any = request
		if suffix == "/preview" {
			input = empty
		}
		admin.request("POST", path+suffix, input, nil, 428, nil)
	}
	withoutCSRF := *admin
	withoutCSRF.csrf = ""
	withoutCSRF.request("POST", path, request, headers, 403, nil)
	tampered := c.CascadeDeleteRequest{IdempotencyKey: c.NewID(), Confirmation: "invalid-" + request.Confirmation}
	cascadeRejected(t, admin, path, tampered, headers, []int{400, 403, 409, 422}, request.Confirmation)
	cascadeRejected(t, foreign, path, request, headers, []int{400, 403, 404, 409, 422}, leaf.ID, request.Confirmation)
	cascadeRejected(t, foreign, path+"/status", request, headers, []int{400, 403, 404, 409, 422}, leaf.ID, request.Confirmation)
	var before c.CascadeDeleteResult
	admin.request("POST", path+"/status", request, headers, 200, &before)
	if before.Status != "not_found" || before.Committed || before.ObjectCount != 0 || before.LinkCount != 0 {
		t.Fatal("status must not initiate deletion")
	}
	checkTree(false)
	for i, suffix := range []string{"", "/status", ""} {
		var result c.CascadeDeleteResult
		admin.request("POST", path+suffix, request, headers, 200, &result)
		if result.Status != "committed" || !result.Committed || result.Error != nil || result.ObjectCount != 4 ||
			result.LinkCount != 3 || i == 0 && result.Replayed || i == 2 && !result.Replayed {
			t.Fatal("inconsistent cascade commit, status or replay")
		}
	}
	checkTree(true)
	for _, survivor := range []c.Instance{spare, outside} {
		var item c.Instance
		admin.request("GET", objects(nodes)+"/"+survivor.ID, nil, nil, 200, &item)
		if item.ID != survivor.ID || item.ETag != survivor.ETag {
			t.Fatal("cascade changed an unrelated instance")
		}
	}
	// 51 objects + 50 edges. Keep setup transactions small under real OPA.
	limitNodes := []c.CascadeDeleteNode{{SchemaID: nodes, ID: outside.ID}}
	for offset := 0; offset < 49; offset += 10 {
		budget := c.WriteTransactionRequest{IdempotencyKey: c.NewID()}
		for i := offset; i < min(offset+10, 49); i++ {
			key := "part-" + strconv.Itoa(i)
			budget.Operations = append(budget.Operations, c.TransactionOperation{ClientKey: key, Operation: "create", SchemaID: nodes,
				Values: map[string]json.RawMessage{nodeName: raw(key)}})
			budget.Links = append(budget.Links, c.TransactionLinkCreate{ClientKey: "edge-" + key, LinkID: trunk,
				Source: c.TransactionEndpoint{ID: outside.ID}, Target: c.TransactionEndpoint{ClientKey: key}})
		}
		var built c.WriteTransactionResult
		admin.request("POST", data+"/data/transactions", budget, nil, 200, &built)
		if !built.Committed || len(built.Results) != len(budget.Operations) || len(built.LinkResults) != len(budget.Links) {
			t.Fatal("unable to prepare cascade budget fixture")
		}
		for _, result := range built.LinkResults {
			edge := result.Instance
			limitNodes = append(limitNodes, c.CascadeDeleteNode{SchemaID: nodes, ID: edge.TargetID, ParentSchemaID: nodes, ParentID: outside.ID, Depth: 1, LinkID: trunk, EdgeID: edge.ID})
		}
	}
	excess := attach(trunk, outside.ID, spare.ID)
	admin.request("POST", objects(nodes)+"/"+outside.ID+"/cascade-delete/preview", empty, match(outside.ETag), 422, nil)
	admin.request("GET", objects(nodes)+"/"+outside.ID, nil, nil, 200, nil)
	// Remove only the extra edge. The largest whole tree below 100 operations
	// must be previewed, deleted and recovered in one request per step.
	detach(excess)
	limitPath := objects(nodes) + "/" + outside.ID + "/cascade-delete"
	started := time.Now()
	limitRequest := cascadePreview(t, admin, limitPath, match(outside.ETag), limitNodes)
	previewDuration := time.Since(started)
	var durations []time.Duration
	for _, suffix := range []string{"", "/status"} {
		started = time.Now()
		var result c.CascadeDeleteResult
		admin.request("POST", limitPath+suffix, limitRequest, match(outside.ETag), 200, &result)
		durations = append(durations, time.Since(started))
		if !result.Committed || result.Status != "committed" || result.ObjectCount != 50 || result.LinkCount != 49 {
			t.Fatal("incomplete maximum-size cascade")
		}
	}
	admin.request("GET", objects(nodes)+"/"+outside.ID, nil, nil, 404, nil)
	admin.request("GET", objects(nodes)+"/"+spare.ID, nil, nil, 200, nil)
	t.Logf("cascade_limit objects=50 links=49 preview_ms=%d execute_ms=%d status_ms=%d", previewDuration.Milliseconds(), durations[0].Milliseconds(), durations[1].Milliseconds())
}

func verifyCascadeDirectory(t *testing.T, admin *publicSecurityHTTP, meta, nodes, leaves string,
	tree, files, disabled, plain c.CurrentDefinition) {
	t.Helper()
	for _, schema := range []string{nodes, leaves} {
		var page struct {
			Data []struct {
				LinkRef                                        struct{ ID string }
				Direction                                      string
				Composition, CascadeDeleteParts, RequiredOwner bool
			}
		}
		admin.request("GET", meta+"/metadata/schemas/"+schema+"/links", nil, nil, 200, &page)
		expected := map[string]*c.Link{}
		for _, current := range []c.CurrentDefinition{tree, files, disabled, plain} {
			d := current.Definition
			if d.Link.SourceSchemaID == schema {
				expected[d.ID+"/out"] = d.Link
			}
			if d.Link.TargetSchemaID == schema {
				expected[d.ID+"/in"] = d.Link
			}
		}
		for _, row := range page.Data {
			key := row.LinkRef.ID + "/" + row.Direction
			link := expected[key]
			if link == nil || row.Composition != link.Composition || row.CascadeDeleteParts != link.CascadeDeleteParts ||
				row.RequiredOwner != link.RequiredOwner {
				t.Fatal("cascade navigation flags or direction did not match publication")
			}
			delete(expected, key)
		}
		if len(expected) != 0 {
			t.Fatal("missing cascade directory entry")
		}
	}
	// Only a new managed composition can opt in. Reject a plain Link, and
	// verify a draft cannot enable or remove cascading on an existing Link.
	d := plain.Definition
	d.Name, d.ID, d.TenantID = "非法普通级联", "", ""
	link := *d.Link
	link.CascadeDeleteParts = true
	d.Link = &link
	admin.request("POST", meta+"/metadata/definitions", d, nil, 422, nil)
	for _, current := range []c.CurrentDefinition{disabled, tree} {
		candidate := current.Definition
		link := *candidate.Link
		link.CascadeDeleteParts = !link.CascadeDeleteParts
		candidate.Link = &link
		path := meta + "/metadata/definitions/" + candidate.ID
		var rejection c.Error
		admin.request("PUT", path+"/draft", candidate, map[string]string{"If-Match": strconv.Quote(current.ETag)}, 422, &rejection)
		if rejection.Code != "migration_required" {
			t.Fatal("changing cascade mode must fail before storing draft")
		}
		var unchanged c.CurrentDefinition
		admin.request("GET", path, nil, nil, 200, &unchanged)
		if unchanged.ETag != current.ETag || unchanged.Definition.Link == nil || unchanged.Definition.Link.CascadeDeleteParts != current.Definition.Link.CascadeDeleteParts {
			t.Fatal("cascade configuration changed after rejected draft")
		}
	}
}

func verifyCascadePermissions(t *testing.T, admin *publicSecurityHTTP, meta, tenant, password string,
	login func(string, string) *publicSecurityHTTP, path string, match map[string]string, want []c.CascadeDeleteNode, leafField string) {
	t.Helper()
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "级联删除验收"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "cascade-editor", DisplayName: "级联操作员",
		Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	policyURL := meta + "/metadata/admin/policy"
	var policy c.PolicyRecord
	admin.request("GET", policyURL, nil, nil, 200, &policy)
	base := slices.Clone(policy.Current.Rules)
	leaf := want[len(want)-1]
	// Grant only the operations needed for this graph. A missing permission
	// or a row condition on its deepest child must block the entire plan.
	apply := func(restrict string) {
		t.Helper()
		policy.Current.Rules = slices.Clone(base)
		grant := func(operation, resource string) {
			if resource == leaf.LinkID && operation == restrict {
				return
			}
			rule := c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: operation,
				ResourceID: resource, ReadFields: []string{"*"}}
			if resource == leaf.SchemaID && operation == restrict {
				rule.RowFilter = &c.Expression{Op: "eq", Field: leafField, Value: raw("allowed")}
			}
			policy.Current.Rules = append(policy.Current.Rules, rule)
		}
		if restrict != "reset" {
			for _, id := range []string{want[0].SchemaID, leaf.SchemaID} {
				grant("instance.read", id)
				grant("instance.query", id)
				grant("instance.delete", id)
			}
			for _, id := range []string{want[1].LinkID, leaf.LinkID} {
				grant("link.query", id)
				grant("link.delete", id)
			}
		}
		h := admin.request("PUT", policyURL, policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
		admin.request("POST", policyURL+"/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
		admin.request("GET", policyURL, nil, nil, 200, &policy)
	}
	apply("")
	defer apply("reset")
	user := login(tenant, "cascade-editor")
	user.t = t
	approved := cascadePreview(t, user, path, match, want)
	hidden := []string{leaf.ID, leaf.EdgeID, "private-leaf", approved.Confirmation}
	for _, op := range []string{"link.delete", "link.query", "instance.read", "instance.query", "instance.delete"} {
		apply(op)
		cascadeRejected(t, user, path+"/preview", struct{}{}, match, []int{403, 404, 409}, hidden...)
		if op == "link.delete" {
			cascadeRejected(t, user, path, approved, match, []int{403, 404, 409, 200}, hidden...)
		}
	}
}
