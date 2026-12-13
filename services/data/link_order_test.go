package data

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestOrderedLinkDefinition(t *testing.T) {
	base := c.Link{Ordered: true, Cardinality: "N:M", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}
	if c.ValidateLinkTopology(&base) != nil {
		t.Fatal("ordered membership rejected")
	}
	for _, mutate := range []func(*c.Link){
		func(l *c.Link) { l.Topology = "dag" }, func(l *c.Link) { l.ContextSchemaID = c.NewID() }, func(l *c.Link) { l.StorageBinding = nil },
	} {
		copy := base
		mutate(&copy)
		if c.ValidateLinkTopology(&copy) == nil {
			t.Fatal("incompatible ordering accepted")
		}
	}
}

func TestMySQLOrderedLinkMembers(t *testing.T) {
	f := newTransactionFixture(t)
	d := c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindLink, Name: "有序成员", Link: &c.Link{
		SourceSchemaID: f.current.Definition.ID, TargetSchemaID: f.current.Definition.ID, ForwardName: "成员", ReverseName: "归属", Cardinality: "N:M", OnDelete: "restrict", Ordered: true, StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}}
	property := c.NewID()
	d.Link.Properties = []c.LinkProperty{{ID: property, Name: "备注", DataType: "string"}}
	link := f.publishTestLink(t, d)
	root, other := f.create("ROUTE"), f.create("OTHER")
	members := []c.Instance{f.create("A"), f.create("B"), f.create("C"), f.create("D"), f.create("E")}
	base := "/data/links/" + link.Definition.ID
	call := func(method, path string, body any, tag string) *httptest.ResponseRecorder {
		encoded := mustMutationJSON(t, body)
		r := httptest.NewRequest(method, base+path, bytes.NewReader(encoded))
		r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
		if tag != "" {
			r.Header.Set("If-Match", strconv.Quote(tag))
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w
	}
	request := func(method, path string, body any, tag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := call(method, path, body, tag)
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d %s", method, path, w.Code, want, w.Body)
		}
		return w
	}
	list := func(source string) c.LinkOrderPage {
		return mutationDecode[c.LinkOrderPage](t, request("GET", "/order?sourceId="+source, nil, "", 200))
	}
	snapshot := list(root.ID)
	if !snapshot.Complete || len(snapshot.Data) != 0 || len(snapshot.ETag) != 64 {
		t.Fatal("invalid empty range")
	}
	insert := func(target, before string) c.LinkOrderResult {
		snapshot := list(root.ID)
		return mutationDecode[c.LinkOrderResult](t, request("POST", "/order", c.LinkOrderChange{SourceID: root.ID, TargetID: target, BeforeID: before}, snapshot.ETag, 200))
	}
	b := insert(members[1].ID, "")
	cedge := insert(members[2].ID, "")
	a := insert(members[0].ID, b.Instance.ID)
	ordinary := mutationDecode[c.LinkInstance](t, request("POST", "/instances", c.LinkWriteRequest{SourceID: root.ID, TargetID: members[3].ID, Values: map[string]json.RawMessage{property: json.RawMessage(strconv.Quote("保留属性"))}}, "", 201))
	check := func(ids ...string) {
		t.Helper()
		page := list(root.ID)
		if len(page.Data) != len(ids) {
			t.Fatal("member count changed")
		}
		for i, id := range ids {
			if page.Data[i].ID != id {
				t.Fatalf("wrong order at %d", i)
			}
			prev, next := "", ""
			if i > 0 {
				prev = ids[i-1]
			}
			if i+1 < len(ids) {
				next = ids[i+1]
			}
			if page.Data[i].PreviousEdgeID != prev || page.Data[i].NextEdgeID != next {
				t.Fatal("wrong adjacent membership")
			}
		}
	}
	check(a.Instance.ID, b.Instance.ID, cedge.Instance.ID, ordinary.ID)
	first := mutationDecode[c.LinkOrderPage](t, request("GET", "/order?sourceId="+root.ID+"&limit=2", nil, "", 200))
	second := mutationDecode[c.LinkOrderPage](t, request("GET", "/order?sourceId="+root.ID+"&limit=2&cursor="+first.NextCursor, nil, "", 200))
	if !first.HasMore || second.HasMore || second.Data[0].ID != cedge.Instance.ID {
		t.Fatal("pagination changed order")
	}
	reverse := mutationDecode[c.LinkOrderPage](t, request("GET", "/order?sourceId="+root.ID+"&direction=desc", nil, "", 200))
	if reverse.Data[0].ID != ordinary.ID || reverse.Data[3].ID != a.Instance.ID {
		t.Fatal("descending order invalid")
	}
	old := list(root.ID)
	if string(old.Data[3].Values[property]) != strconv.Quote("保留属性") {
		t.Fatal("ordered list lost edge values")
	}
	update := request("PUT", "/instances/"+a.Instance.ID+"/values", map[string]any{"values": map[string]string{property: "修改属性"}}, a.Instance.ETag, 200)
	a.Instance = mutationDecode[c.LinkInstance](t, update)
	request("PUT", "/order", c.LinkOrderChange{SourceID: root.ID, EdgeID: ordinary.ID, BeforeID: b.Instance.ID}, old.ETag, 412)
	old = list(root.ID)
	body := c.LinkOrderChange{SourceID: root.ID, EdgeID: ordinary.ID, BeforeID: b.Instance.ID}
	request("PUT", "/order", body, "", 428)
	request("PUT", "/order", body, old.ETag, 200)
	request("PUT", "/order", body, old.ETag, 412)
	request("GET", "/order?sourceId="+root.ID+"&limit=2&cursor="+first.NextCursor, nil, "", 422)
	check(a.Instance.ID, ordinary.ID, b.Instance.ID, cedge.Instance.ID)
	snapshot = list(root.ID)
	request("PUT", "/order", c.LinkOrderChange{SourceID: root.ID, EdgeID: a.Instance.ID, AfterID: cedge.Instance.ID}, snapshot.ETag, 200)
	check(ordinary.ID, b.Instance.ID, cedge.Instance.ID, a.Instance.ID)
	// Two readers of the same scope cannot both overwrite its order.
	snapshot = list(root.ID)
	statuses := make(chan int, 2)
	var wg sync.WaitGroup
	for _, id := range []string{a.Instance.ID, cedge.Instance.ID} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			statuses <- call("PUT", "/order", c.LinkOrderChange{SourceID: root.ID, EdgeID: id, BeforeID: ordinary.ID}, snapshot.ETag).Code
		}(id)
	}
	wg.Wait()
	close(statuses)
	counts := map[int]int{}
	for status := range statuses {
		counts[status]++
	}
	if counts[200] != 1 || counts[412] != 1 {
		t.Fatalf("lost order update: %v", counts)
	}
	snapshot = list(root.ID)
	for i, m := range snapshot.Data {
		if _, err := f.engine.DB().Exec("UPDATE "+quote(linkTableName(d.ID))+" SET order_key=? WHERE tenant_id=? AND id=?", i+1, f.p.TenantID, m.ID); err != nil {
			t.Fatal(err)
		}
	}
	snapshot = list(root.ID)
	inserted := insert(members[4].ID, snapshot.Data[1].ID)
	rebalanced := list(root.ID)
	if rebalanced.Data[1].ID != inserted.Instance.ID {
		t.Fatal("dense key insertion failed")
	}
	var nonpositive int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM " + quote(linkTableName(d.ID)) + " WHERE order_key<=0").Scan(&nonpositive); err != nil || nonpositive != 0 {
		t.Fatal("temporary order key committed")
	}
	// Independent ranges may contain the same member at different positions.
	empty := list(other.ID)
	separate := mutationDecode[c.LinkOrderResult](t, request("POST", "/order", c.LinkOrderChange{SourceID: other.ID, TargetID: members[0].ID}, empty.ETag, 200))
	snapshot = list(root.ID)
	request("PUT", "/order", c.LinkOrderChange{SourceID: root.ID, EdgeID: a.Instance.ID, BeforeID: separate.Instance.ID}, snapshot.ETag, 404)
	if len(list(other.ID).Data) != 1 {
		t.Fatal("another source range changed")
	}
	// Hidden members never cause their visible neighbors to be joined together.
	hidden := rebalanced.Data[1]
	var code string
	for _, m := range members {
		if m.ID == hidden.TargetID {
			code = string(m.Values[testFieldCode])
		}
	}
	f.mu.Lock()
	f.policy["instance.query"] = c.Decision{Allow: true, State: "hidden", ReadFields: []string{"*"}, RowFilter: &c.Expression{Op: "ne", Field: testFieldCode, Value: json.RawMessage(code)}}
	f.mu.Unlock()
	restricted := list(root.ID)
	encoded, _ := json.Marshal(restricted)
	if restricted.Complete || bytes.Contains(encoded, []byte(hidden.ID)) || bytes.Contains(encoded, []byte(hidden.TargetID)) {
		t.Fatal("hidden membership leaked")
	}
	for _, m := range restricted.Data {
		if m.ID == rebalanced.Data[0].ID && m.NextEdgeID != "" {
			t.Fatal("hidden gap collapsed")
		}
		if m.ID == rebalanced.Data[2].ID && m.PreviousEdgeID != "" {
			t.Fatal("hidden gap collapsed")
		}
	}
	request("PUT", "/order", c.LinkOrderChange{SourceID: root.ID, EdgeID: a.Instance.ID}, restricted.ETag, 403)
	f.mu.Lock()
	delete(f.policy, "instance.query")
	f.mu.Unlock()
	// Removing a membership keeps the target object and invalidates old cursors.
	snapshot = list(root.ID)
	request("DELETE", "/instances/"+inserted.Instance.ID, nil, inserted.Instance.ETag, 204)
	if len(list(root.ID).Data) != 4 {
		t.Fatal("membership deletion failed")
	}
	f.call("GET", "/instances/"+members[4].ID, nil, "", 200)
	var reorderEvents int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_outbox WHERE tenant_id=? AND schema_id=? AND event_type='link.reordered'", f.p.TenantID, d.ID).Scan(&reorderEvents); err != nil || reorderEvents != 3 {
		t.Fatal("reorder event did not match committed moves")
	}
	// The generic object/Link transaction appends to the same authoritative order.
	tx := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.current.Definition.ID, "parent", "TXROUTE"), transactionCreate(f.current.Definition.ID, "child", "TXMEMBER")}, Links: []c.TransactionLinkCreate{{LinkID: d.ID, ClientKey: "edge", Source: c.TransactionEndpoint{ClientKey: "parent"}, Target: c.TransactionEndpoint{ClientKey: "child"}}}}
	result := f.transaction(tx, false, 200)
	if len(list(result.LinkResults[0].Instance.SourceID).Data) != 1 {
		t.Fatal("transaction did not append ordered edge")
	}
}
