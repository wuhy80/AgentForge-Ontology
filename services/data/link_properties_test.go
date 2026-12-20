package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestEdgeValueTypes(t *testing.T) {
	field := c.LinkProperty{ID: c.NewID(), Name: "数量", DataType: "int64"}
	link := &c.Link{Properties: []c.LinkProperty{field}, StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}
	if c.ValidateLinkProperties(link) != nil {
		t.Fatal("valid property rejected")
	}
	for _, bad := range []string{"1", "null", `"9223372036854775808"`} {
		if validateEdgeValues(link, map[string]json.RawMessage{field.ID: json.RawMessage(bad)}) == nil {
			t.Fatal("invalid integer accepted")
		}
	}
	link.Properties = append(link.Properties, field)
	if c.ValidateLinkProperties(link) == nil {
		t.Fatal("duplicate accepted")
	}
	link.Properties = link.Properties[:1]
	link.StorageBinding.Mode = "junction"
	if c.ValidateLinkProperties(link) == nil {
		t.Fatal("mapped property accepted")
	}
}

func TestMySQLManagedLinkValues(t *testing.T) {
	f := newTransactionFixture(t)
	id := c.NewID()
	link := f.addLinkDefinition(t, "N:M", "dag", c.LinkProperty{ID: id, Name: "数量", DataType: "decimal"})
	a, b := f.create("ROOT"), f.create("CHILD")
	base := "/data/links/" + link.Definition.ID + "/instances"
	request := func(method, path string, body any, tag string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, base+path, bytes.NewReader(mustMutationJSON(t, body)))
		r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
		if tag != "" {
			r.Header.Set("If-Match", tag)
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s expected %d got %d %s", method, status, w.Code, w.Body)
		}
		return w
	}
	const amount = "9007199254740993.001"
	values := map[string]string{id: amount}
	create := map[string]any{"sourceId": a.ID, "targetId": b.ID, "values": values}
	first := request("POST", "", create, "", 201)
	edge := mutationDecode[c.LinkInstance](t, first)
	check := func(expected string) {
		t.Helper()
		for _, path := range []string{"?limit=10&direction=out&instanceId=" + a.ID, "?limit=10&direction=in&instanceId=" + b.ID} {
			list := mutationDecode[struct {
				Data []c.LinkInstance `json:"data"`
			}](t, request("GET", path, nil, "", 200))
			if len(list.Data) != 1 || string(list.Data[0].Values[id]) != expected {
				t.Fatal("unexpected edge values")
			}
		}
	}
	check(`"` + amount + `"`)
	path := "/" + edge.ID + "/values"
	tag := first.Header().Get("ETag")
	body := map[string]any{"values": map[string]string{}}
	request("PUT", path, body, "", 428)
	request("PUT", path, map[string]any{"values": map[string]string{c.NewID(): "1"}}, tag, 422)
	request("PUT", path, map[string]any{}, tag, 422)
	updated := request("PUT", path, body, tag, 200)
	request("PUT", path, body, tag, 412)
	check("")
	values[id] = "1.5"
	last := request("PUT", path, map[string]any{"values": values}, updated.Header().Get("ETag"), 200)
	check(`"1.5"`)
	for _, op := range []string{"link.create", "link.delete"} {
		f.mu.Lock()
		previous, ok := f.policy[op]
		f.policy[op] = c.Decision{Allow: false, State: "mutation-policy-1"}
		f.mu.Unlock()
		request("PUT", path, body, last.Header().Get("ETag"), 403)
		f.mu.Lock()
		if ok {
			f.policy[op] = previous
		} else {
			delete(f.policy, op)
		}
		f.mu.Unlock()
		check(`"1.5"`)
	}
}

func TestMySQLManagedLinkValuesConcurrentUpdate(t *testing.T) {
	f := newTransactionFixture(t)
	field := c.NewID()
	link := f.addLinkDefinition(t, "N:M", "dag", c.LinkProperty{ID: field, Name: "金额", DataType: "decimal"})
	source, target := f.create("ROOT"), f.create("CHILD")
	base := "/data/links/" + link.Definition.ID + "/instances"
	ctx, cancel := context.WithTimeout(platform.WithPrincipal(t.Context(), f.p), 10*time.Second)
	defer cancel()
	create := c.LinkWriteRequest{SourceID: source.ID, TargetID: target.ID, Values: map[string]json.RawMessage{field: raw("1.00")}}
	first := httptest.NewRecorder()
	f.handler.ServeHTTP(first, httptest.NewRequestWithContext(ctx, "POST", base, bytes.NewReader(mustMutationJSON(t, create))))
	if first.Code != 201 {
		t.Fatalf("create edge: HTTP %d", first.Code)
	}
	edge := mutationDecode[c.LinkInstance](t, first)
	tag := first.Header().Get("ETag")
	if edge.ETag == "" || tag != strconv.Quote(edge.ETag) {
		t.Fatal("missing or inconsistent initial edge ETag")
	}

	// Model two admitted requests on separate replicas. The process-wide
	// single-request limiter would otherwise serialize them before MySQL.
	writeCtx := context.WithValue(ctx, dataBudgetContextKey{}, dataServiceLimiter)
	// Hold both PUTs at their first link authorization before either can write.
	cfg := f.core.cfg
	authorizer := cfg.Authorizer
	var arrivals atomic.Int32
	start := make(chan struct{})
	cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if req.Operation == "link.delete" {
			if arrivals.Add(1) == 2 {
				close(start)
			}
			select {
			case <-start:
			case <-ctx.Done():
				return c.Decision{}, ctx.Err()
			}
		}
		return authorizer.Authorize(ctx, p, req)
	})
	handler := NewHandler(cfg)
	amounts := [2]string{"9007199254740993.001", "9007199254740993.002"}
	var responses [2]*httptest.ResponseRecorder
	var wg sync.WaitGroup
	for i, amount := range amounts {
		body := mustMutationJSON(t, map[string]any{"values": map[string]string{field: amount}})
		req := httptest.NewRequestWithContext(writeCtx, "PUT", base+"/"+edge.ID+"/values", bytes.NewReader(body))
		req.Header.Set("If-Match", tag)
		responses[i] = httptest.NewRecorder()
		wg.Go(func() { handler.ServeHTTP(responses[i], req) })
	}
	wg.Wait()
	if arrivals.Load() < 2 {
		t.Fatal("updates did not overlap at link authorization")
	}

	winner := 0
	if responses[1].Code == 200 {
		winner = 1
	}
	success, conflict := responses[winner], responses[1-winner]
	if success.Code != 200 || conflict.Code != 412 {
		t.Fatalf("same ETag updates: HTTP %d and %d, want one 200 and one 412", responses[0].Code, responses[1].Code)
	}
	if mutationDecode[c.Error](t, conflict).Code != "precondition_failed" {
		t.Fatal("losing update did not report a stale ETag")
	}
	updated := mutationDecode[c.LinkInstance](t, success)
	want := strconv.Quote(amounts[winner])
	if updated.ID != edge.ID || updated.ETag == "" || updated.ETag == edge.ETag || success.Header().Get("ETag") != strconv.Quote(updated.ETag) ||
		len(updated.Values) != 1 || string(updated.Values[field]) != want {
		t.Fatal("winning response did not return its submitted value and a new ETag")
	}
	var stored []byte
	var etag string
	var values map[string]json.RawMessage
	if err := f.engine.DB().QueryRowContext(ctx, "SELECT edge_values,etag FROM "+quote(linkTableName(link.Definition.ID))+" WHERE tenant_id=? AND id=?", f.p.TenantID, edge.ID).Scan(&stored, &etag); err != nil {
		t.Fatal("read committed edge failed")
	}
	if etag != updated.ETag || json.Unmarshal(stored, &values) != nil || len(values) != 1 || string(values[field]) != want {
		t.Fatal("committed edge differs from the winning update")
	}
	var events int
	if err := f.engine.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM af_data_outbox WHERE tenant_id=? AND schema_id=? AND entity_id=? AND event_type='link.updated'", f.p.TenantID, link.Definition.ID, edge.ID).Scan(&events); err != nil || events != 1 {
		t.Fatal("expected exactly one committed edge update event")
	}
}

func TestMySQLRowEdgeProperties(t *testing.T) {
	f := newSavedQueriesFixture(t)
	schema := f.definition.ID
	amount, flag, quantity, label := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	link := c.Definition{ID: c.NewID(), TenantID: f.tenant, Kind: c.KindLink, Name: "相关对象", Link: &c.Link{
		SourceSchemaID: schema, TargetSchemaID: schema, ForwardName: "相关", ReverseName: "来源", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
		Properties: []c.LinkProperty{{ID: amount, Name: "金额", DataType: "decimal"}, {ID: flag, Name: "确认", DataType: "boolean"}, {ID: quantity, Name: "数量", DataType: "int64"}, {ID: label, Name: "描述", DataType: "string"}}}}
	publishRowDefinition(t, f.mappedIntegrationFixture, link)
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TABLE IF EXISTS " + quote(linkTableName(link.ID))) })
	create := func() string {
		body := c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{f.definition.Schema.Properties[0].ID: raw("A")}}
		return mutationDecode[c.Instance](t, f.own("POST", "/data/schemas/"+schema+"/instances", "", body, 201)).ID
	}
	root := create()
	amounts := []string{"9007199254740993.000000000001", "9007199254740993.000000000002"}
	for i, value := range amounts {
		body := c.LinkWriteRequest{SourceID: root, TargetID: create(), Values: map[string]json.RawMessage{amount: raw(value), flag: raw(i == 1), quantity: raw("9223372036854775807"), label: raw("中文")}}
		f.own("POST", "/data/links/"+link.ID+"/instances", "", body, 201)
	}
	key := "en1." + amount
	q := c.QuerySpec{From: c.Source{SchemaID: schema}, Rows: &c.RowQuery{Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: schema, Alias: "主"}, {ID: "n1", SchemaID: schema, Alias: "次"}}, Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: link.ID, Direction: "out"}}}, Select: []string{key, "en1." + flag, "en1." + quantity, "en1." + label}, Where: &c.Expression{Field: key, Op: "gte", Value: raw(amounts[0])}, OrderBy: []c.Order{{Field: key, Direction: "asc"}}, Page: c.Page{Limit: 1}}
	run := func() c.QueryResult {
		return mutationDecode[c.QueryResult](t, f.own("POST", "/data/query", "", q, 200))
	}
	bound := mutationDecode[c.QueryBinding](t, f.own("POST", "/data/query/bind", "", q, 200))
	if len(bound.Fields) != 4 || bound.Fields[0].Name != "次.关系.金额" {
		t.Fatal("missing logical edge fields")
	}
	for i, value := range amounts {
		result := run()
		if len(result.Rows) != 1 || result.HasMore != (i == 0) {
			t.Fatal("wrong row count")
		}
		values := result.Rows[0].Values
		if string(values[key]) != string(raw(value)) || string(values["en1."+flag]) != string(raw(i == 1)) || string(values["en1."+quantity]) != `"9223372036854775807"` || string(values["en1."+label]) != `"中文"` {
			t.Fatalf("edge values changed: %v", values)
		}
		q.Page.Cursor = result.NextCursor
	}
	f.input.Query = q
	f.input.Query.Where = &c.Expression{Field: key, Op: "eq", Parameter: "金额"}
	f.input.Parameters = []c.SavedQueryParameter{declarationForProperty("金额", bound.Fields[0], false)}
	saved := mutationDecode[c.SavedQuery](t, f.own("POST", "/data/saved-queries", "", f.input, 201))
	path := "/data/saved-queries/" + saved.ID + "/execute"
	request := c.SavedQueryExecuteRequest{Parameters: map[string]json.RawMessage{"金额": raw(amounts[1])}}
	savedResult := mutationDecode[c.QueryResult](t, f.own("POST", path, "", request, 200))
	if len(savedResult.Rows) != 1 || string(savedResult.Rows[0].Values[key]) != string(raw(amounts[1])) {
		t.Fatal("saved edge binding changed")
	}
	branch := q
	branch.Rows = &c.RowQuery{Nodes: append(q.Rows.Nodes, c.RowQueryNode{ID: "n2", SchemaID: schema, Alias: "另一对象"}), Joins: append(q.Rows.Joins, c.RowQueryJoin{From: "n0", To: "n2", LinkID: link.ID, Direction: "out"})}
	other := "en2." + amount
	branch.Select = []string{key, other}
	branch.Where = &c.Expression{Op: "and", Args: []c.Expression{{Op: "eq", Field: key, Value: raw(amounts[0])}, {Op: "eq", Field: other, Value: raw(amounts[1])}}}
	result := mutationDecode[c.QueryResult](t, f.own("POST", "/data/query", "", branch, 200))
	if len(result.Rows) != 1 || string(result.Rows[0].Values[key]) != string(raw(amounts[0])) || string(result.Rows[0].Values[other]) != string(raw(amounts[1])) {
		t.Fatal("repeated Link roles were conflated")
	}
	q.Rows.Joins[0].Direction = "in"
	q.Page = c.Page{Limit: 10}
	q.Where.Op = "gt"
	if got := run(); len(got.Rows) != 1 || string(got.Rows[0].Values[key]) != string(raw(amounts[1])) {
		t.Fatal("reverse filter lost precision")
	}
	q.Rows.Joins[0].Type = "left"
	q.Where = nil
	if got := run(); len(got.Rows) != 3 || string(got.Rows[0].Values[key]) != "null" {
		t.Fatal("left join missing null")
	}
	q.Select = []string{"en0." + amount}
	f.own("POST", "/data/query/bind", "", q, 422)
	f.own("POST", "/data/query", "", q, 422)
	q.Select = []string{key}
	f.authorize = func(r c.AuthorizationRequest) c.Decision {
		d := f.decision
		if r.ResourceID == link.ID && r.Operation == "link.query" {
			d.LinkPropertyScope = true
			d.ReadFields = []string{flag}
		}
		return d
	}
	f.own("POST", "/data/query/bind", "", q, 422)
	f.own("POST", "/data/query", "", q, 422)
	f.own("POST", path, "", request, 422)
	f.authorize = func(r c.AuthorizationRequest) c.Decision {
		d := f.decision
		if r.ResourceID == link.ID && r.Operation == "link.query" {
			d.Allow = false
		}
		return d
	}
	f.own("POST", path, "", request, 403)
	f.own("POST", "/data/query/bind", "", q, 403)
	f.own("POST", "/data/query", "", q, 403)
}

func TestMySQLLinkPropertyAuthorization(t *testing.T) {
	f := newTransactionFixture(t)
	visible, readonly, secret := c.NewID(), c.NewID(), c.NewID()
	link := f.addLinkDefinition(t, "N:M", "dag",
		c.LinkProperty{ID: visible, Name: "备注", DataType: "string"},
		c.LinkProperty{ID: readonly, Name: "审批", DataType: "boolean"},
		c.LinkProperty{ID: secret, Name: "成本", DataType: "decimal"})
	a, b := f.create("ROOT"), f.create("CHILD")
	base := "/data/links/" + link.Definition.ID
	request := func(method, path string, body any, etag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, base+path, bytes.NewReader(mustMutationJSON(t, body)))
		r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
		if etag != "" {
			r.Header.Set("If-Match", etag)
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d want %d %s", method, path, w.Code, want, w.Body)
		}
		return w
	}
	all := map[string]json.RawMessage{visible: raw("原备注"), readonly: raw(false), secret: raw("9007199254740993.001")}
	first := request("POST", "/instances", c.LinkWriteRequest{SourceID: a.ID, TargetID: b.ID, Values: all}, "", 201)
	edge := mutationDecode[c.LinkInstance](t, first)
	set := func(read, write []string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.policy["link.query"] = c.Decision{Allow: true, State: "scoped", LinkPropertyScope: true, ReadFields: read}
		f.policy["link.create"] = c.Decision{Allow: true, State: "scoped", LinkPropertyScope: true, WriteFields: write}
		f.policy["link.delete"] = c.Decision{Allow: true, State: "scoped"}
	}
	set([]string{visible, readonly}, []string{visible})
	caps := mutationDecode[c.LinkWriteCapabilities](t, request("GET", "/write-capabilities", nil, "", 200))
	if len(caps.ReadableFields) != 2 || len(caps.WritableFields) != 1 || len(caps.EditableFields) != 1 || caps.EditableFields[0] != visible {
		t.Fatal("wrong property capability")
	}
	page := request("GET", "/instances?direction=out&limit=10&instanceId="+a.ID, nil, "", 200)
	if bytes.Contains(page.Body.Bytes(), []byte(secret)) || bytes.Contains(page.Body.Bytes(), []byte("9007199254740993")) {
		t.Fatal("hidden property leaked")
	}
	path := "/instances/" + edge.ID + "/values"
	body := map[string]any{"values": map[string]any{visible: "新备注", readonly: false}}
	update := request("PUT", path, body, first.Header().Get("ETag"), 200)
	if bytes.Contains(update.Body.Bytes(), []byte(secret)) {
		t.Fatal("update leaked hidden property")
	}
	tag := update.Header().Get("ETag")
	request("PUT", path, map[string]any{"values": map[string]string{secret: "1"}}, tag, 403)
	request("PUT", path, map[string]any{"values": map[string]any{readonly: true}}, tag, 403)
	update = request("PUT", path, map[string]any{"values": map[string]string{}}, tag, 200)
	var stored []byte
	if err := f.engine.DB().QueryRow("SELECT edge_values FROM "+quote(linkTableName(edge.LinkID))+" WHERE tenant_id=? AND id=?", f.p.TenantID, edge.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	var values map[string]json.RawMessage
	if json.Unmarshal(stored, &values) != nil || len(values) != 2 || string(values[secret]) != string(all[secret]) || string(values[readonly]) != "false" {
		t.Fatalf("clear changed protected values: %s", stored)
	}
	set(nil, nil)
	page = request("GET", "/instances?direction=out&limit=10&instanceId="+a.ID, nil, "", 200)
	var out struct{ Data []c.LinkInstance }
	if json.Unmarshal(page.Body.Bytes(), &out) != nil || len(out.Data) != 1 || len(out.Data[0].Values) != 0 {
		t.Fatal("empty read grant leaked values")
	}
	caps = mutationDecode[c.LinkWriteCapabilities](t, request("GET", "/write-capabilities", nil, "", 200))
	if len(caps.ReadableFields) != 0 || len(caps.WritableFields) != 0 {
		t.Fatal("empty scope became wildcard")
	}
	request("PUT", path, map[string]any{"values": map[string]string{}}, update.Header().Get("ETag"), 403)
	request("POST", "/instances", c.LinkWriteRequest{SourceID: b.ID, TargetID: a.ID, Values: all}, "", 403)
}
