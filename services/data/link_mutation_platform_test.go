package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLManagedLinkMutations(t *testing.T) {
	testManagedLinkMutations(t, "mysql")
}

func TestPostgreSQLManagedLinkMutations(t *testing.T) {
	testManagedLinkMutations(t, "postgresql")
}

type linkMutationClient struct {
	*managedRelationFixture
	t    *testing.T
	base string
}

func (f linkMutationClient) create(body c.LinkWriteRequest) c.LinkInstance {
	f.t.Helper()
	var edge c.LinkInstance
	header := f.request(f.t, "POST", f.base, body, nil, 201, &edge)
	if !uuidPattern.MatchString(edge.ID) || !uuidPattern.MatchString(edge.ETag) || header.Get("ETag") != strconv.Quote(edge.ETag) ||
		edge.LinkID != f.edge.ID || edge.SourceID != body.SourceID || edge.TargetID != body.TargetID || edge.ContextID != body.ContextID ||
		!reflect.DeepEqual(edge.Values, body.Values) {
		f.t.Fatal("created fact differs from request or has an invalid ETag")
	}
	return edge
}

func (f linkMutationClient) reject(method, suffix string, body any, match string, status int, code string) {
	f.t.Helper()
	var headers map[string]string
	if match != "" {
		headers = map[string]string{"If-Match": match}
	}
	var failure c.Error
	f.request(f.t, method, f.base+suffix, body, headers, status, &failure)
	if failure.Code != code {
		f.t.Fatalf("expected Link error %s", code)
	}
}

func (f linkMutationClient) facts(source, scope string, want ...c.LinkInstance) {
	f.t.Helper()
	path := f.base + "?direction=out&limit=10&instanceId=" + source
	if scope != "" {
		path += "&contextId=" + scope
	}
	var page temporalPage
	f.request(f.t, "GET", path, nil, nil, 200, &page)
	if page.HasMore || page.NextCursor != "" || len(page.Data) != len(want) {
		f.t.Fatal("unexpected committed Link fact count")
	}
	expected := make(map[string]c.LinkInstance, len(want))
	for _, edge := range want {
		expected[edge.ID] = edge
	}
	for _, edge := range page.Data {
		if saved, ok := expected[edge.ID]; !ok || !reflect.DeepEqual(edge, saved) {
			f.t.Fatal("committed Link fact differs from expected state")
		}
		delete(expected, edge.ID)
	}
}

func (f linkMutationClient) checkEvents(created, updated, deleted int) {
	f.t.Helper()
	if f.events(f.t, "") != created+updated+deleted || f.events(f.t, "link.created") != created ||
		f.events(f.t, "link.updated") != updated || f.events(f.t, "link.deleted") != deleted {
		f.t.Fatal("outbox does not match committed Link mutations")
	}
}

func testManagedLinkMutations(t *testing.T, driver string) {
	setup := func(t *testing.T, configure func(*c.Link)) linkMutationClient {
		t.Helper()
		f := newManagedRelationFixture(t, driver, configure)
		return linkMutationClient{managedRelationFixture: f, t: t, base: "/data/links/" + f.edge.ID + "/instances"}
	}
	pair := func(f linkMutationClient) c.LinkWriteRequest {
		f.t.Helper()
		body := c.LinkWriteRequest{SourceID: c.NewID(), TargetID: c.NewID()}
		f.add(f.t, f.left, body.SourceID, "A", "left", nil)
		f.add(f.t, f.right, body.TargetID, "X", "right", nil)
		return body
	}
	match := func(edge c.LinkInstance) map[string]string {
		return map[string]string{"If-Match": strconv.Quote(edge.ETag)}
	}
	allow := c.Decision{Allow: true, State: "allowed", ReadFields: []string{"*"}, WriteFields: []string{"*"}}
	deny := c.Decision{State: "denied"}
	hidden := c.Decision{Allow: true, State: "hidden", ReadFields: []string{"*"},
		RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("unavailable")}}

	t.Run("CreateDeleteAndEndpoints", func(t *testing.T) {
		f := setup(t, nil)
		body := pair(f)
		scoped := body
		scoped.ContextID = c.NewID()
		f.reject("POST", "", scoped, "", 422, "invalid_link_context")
		f.reject("POST", "", c.LinkWriteRequest{SourceID: "invalid", TargetID: body.TargetID}, "", 422, "invalid_link_instance")
		f.reject("POST", "", c.LinkWriteRequest{SourceID: c.NewID(), TargetID: body.TargetID}, "", 404, "not_found")
		other := f.right
		other.TenantID = c.NewID()
		foreign := c.NewID()
		f.add(t, other, foreign, "Y", "right", nil)
		f.reject("POST", "", c.LinkWriteRequest{SourceID: body.SourceID, TargetID: foreign}, "", 404, "not_found")
		f.set(t, "link.create", f.edge.ID, deny)
		f.reject("POST", "", body, "", 403, "forbidden")
		f.set(t, "link.create", f.edge.ID, allow)
		for _, model := range []c.Definition{f.left, f.right} {
			f.set(t, "instance.read", model.ID, deny)
			f.reject("POST", "", body, "", 403, "forbidden")
			f.set(t, "instance.read", model.ID, hidden)
			f.reject("POST", "", body, "", 404, "not_found")
			f.set(t, "instance.read", model.ID, allow)
		}
		f.facts(body.SourceID, "")
		f.checkEvents(0, 0, 0)

		edge := f.create(body)
		path, tag := "/"+edge.ID, strconv.Quote(edge.ETag)
		f.reject("POST", "", body, "", 409, "constraint_conflict")
		f.reject("PUT", path+"/values", map[string]any{"values": map[string]any{}}, tag, 422, "invalid_link_values")
		f.reject("DELETE", path, nil, "", 428, "precondition_required")
		f.reject("DELETE", path, nil, "W/"+tag, 428, "precondition_required")
		f.reject("DELETE", path, nil, strconv.Quote(c.NewID()), 412, "precondition_failed")
		f.set(t, "link.delete", f.edge.ID, deny)
		f.reject("DELETE", path, nil, tag, 403, "forbidden")
		f.set(t, "link.delete", f.edge.ID, allow)
		f.set(t, "instance.read", f.right.ID, hidden)
		f.reject("DELETE", path, nil, tag, 404, "not_found")
		f.set(t, "instance.read", f.right.ID, allow)
		f.facts(body.SourceID, "", edge)
		f.checkEvents(1, 0, 0)
		f.request(t, "DELETE", f.base+path, nil, match(edge), 204, nil)
		f.reject("DELETE", path, nil, tag, 404, "not_found")
		f.facts(body.SourceID, "")
		f.checkEvents(1, 0, 1)
	})

	t.Run("ReplaceValuesAndGrants", func(t *testing.T) {
		note, approved, amount := c.NewID(), c.NewID(), c.NewID()
		f := setup(t, func(link *c.Link) {
			link.Properties = []c.LinkProperty{
				{ID: note, Name: "备注", DataType: "string"},
				{ID: approved, Name: "确认", DataType: "boolean"},
				{ID: amount, Name: "金额", DataType: "decimal"},
			}
		})
		body := pair(f)
		const exact = "9007199254740993.001"
		body.Values = map[string]json.RawMessage{note: raw("原文"), approved: raw(false), amount: raw(exact)}
		write := c.Decision{Allow: true, State: "write", LinkPropertyScope: true, WriteFields: []string{note}}
		read := c.Decision{Allow: true, State: "read", LinkPropertyScope: true, ReadFields: []string{note, approved}}
		f.set(t, "link.create", f.edge.ID, write)
		f.reject("POST", "", body, "", 403, "forbidden_field")
		f.set(t, "link.create", f.edge.ID, allow)
		edge := f.create(body)
		path, tag := "/"+edge.ID+"/values", strconv.Quote(edge.ETag)
		change := map[string]any{"values": map[string]any{note: "新文", approved: false}}
		f.reject("PUT", path, change, "", 428, "precondition_required")
		f.reject("PUT", path, map[string]any{}, tag, 422, "invalid_link_values")
		f.reject("PUT", path, map[string]any{"values": map[string]any{c.NewID(): "x"}}, tag, 422, "unknown_field")
		f.reject("PUT", path, map[string]any{"values": map[string]any{approved: "false"}}, tag, 422, "invalid_value")
		for _, op := range []string{"link.query", "link.create", "link.delete"} {
			f.set(t, op, f.edge.ID, deny)
			f.reject("PUT", path, change, tag, 403, "forbidden")
			f.set(t, op, f.edge.ID, allow)
		}
		f.set(t, "instance.read", f.left.ID, hidden)
		f.reject("PUT", path, change, tag, 404, "not_found")
		f.set(t, "instance.read", f.left.ID, allow)
		f.set(t, "link.query", f.edge.ID, read)
		f.set(t, "link.create", f.edge.ID, c.Decision{Allow: true, State: "no-edit", LinkPropertyScope: true})
		f.reject("PUT", path, map[string]any{"values": map[string]any{}}, tag, 403, "forbidden_field")
		f.set(t, "link.create", f.edge.ID, write)
		f.reject("PUT", path, map[string]any{"values": map[string]any{approved: true}}, tag, 403, "forbidden_field")
		f.reject("PUT", path, map[string]any{"values": map[string]any{amount: exact}}, tag, 403, "forbidden_field")
		f.set(t, "link.query", f.edge.ID, allow)
		f.facts(body.SourceID, "", edge)
		f.set(t, "link.query", f.edge.ID, read)
		f.checkEvents(1, 0, 0)

		replace := func(previous c.LinkInstance, input any) c.LinkInstance {
			t.Helper()
			var updated c.LinkInstance
			header := f.request(t, "PUT", f.base+path, input, match(previous), 200, &updated)
			if updated.ID != edge.ID || updated.LinkID != edge.LinkID || updated.SourceID != edge.SourceID || updated.TargetID != edge.TargetID ||
				!uuidPattern.MatchString(updated.ETag) || updated.ETag == previous.ETag || header.Get("ETag") != strconv.Quote(updated.ETag) {
				t.Fatal("replacement changed fact identity or failed to rotate its ETag")
			}
			f.facts(body.SourceID, "", updated)
			return updated
		}
		updated := replace(edge, change)
		if len(updated.Values) != 2 || !bytes.Equal(updated.Values[note], raw("新文")) || !bytes.Equal(updated.Values[approved], raw(false)) {
			t.Fatal("replacement did not respect the readable field scope")
		}
		f.reject("PUT", path, change, tag, 412, "precondition_failed")
		f.reject("DELETE", "/"+edge.ID, nil, tag, 412, "precondition_failed")
		cleared := replace(updated, map[string]any{"values": map[string]any{}})
		if len(cleared.Values) != 1 || !bytes.Equal(cleared.Values[approved], raw(false)) {
			t.Fatal("empty replacement should clear only editable values")
		}
		// Restore visibility to check the hidden exact decimal survived both writes.
		f.set(t, "link.query", f.edge.ID, allow)
		cleared.Values[amount] = raw(exact)
		f.facts(body.SourceID, "", cleared)
		f.checkEvents(1, 2, 0)
	})

	t.Run("ConcurrentETag", func(t *testing.T) {
		field := c.NewID()
		f := setup(t, func(link *c.Link) {
			link.Properties = []c.LinkProperty{{ID: field, Name: "金额", DataType: "decimal"}}
		})
		body := pair(f)
		body.Values = map[string]json.RawMessage{field: raw("1.000")}
		edge := f.create(body)
		// Model two already admitted requests as in the MySQL concurrency test.
		// Either may win, so collect both responses before checking statuses.
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		p := c.Principal{TenantID: f.left.TenantID, Subject: "read-test"}
		ctx = platform.WithPrincipal(ctx, p)
		ctx = platform.WithSessionUser(ctx, c.User{TenantID: p.TenantID, ID: p.Subject, Enabled: true})
		ctx = context.WithValue(ctx, dataBudgetContextKey{}, dataServiceLimiter)
		values := [2]string{"9007199254740993.001", "9007199254740993.002"}
		var results [2]*httptest.ResponseRecorder
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, value := range values {
			payload := mustMutationJSON(t, map[string]any{"values": map[string]string{field: value}})
			r := httptest.NewRequestWithContext(ctx, "PUT", f.base+"/"+edge.ID+"/values", bytes.NewReader(payload))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("If-Match", strconv.Quote(edge.ETag))
			results[i] = httptest.NewRecorder()
			wg.Go(func() {
				<-start
				f.app.ServeHTTP(results[i], r)
			})
		}
		close(start)
		wg.Wait()
		winner := 0
		if results[1].Code == 200 {
			winner = 1
		}
		ok, stale := results[winner], results[1-winner]
		if ok.Code != 200 || stale.Code != 412 || mutationDecode[c.Error](t, stale).Code != "precondition_failed" {
			t.Fatalf("expected one committed update and one stale ETag, got HTTP %d and %d", ok.Code, stale.Code)
		}
		saved := mutationDecode[c.LinkInstance](t, ok)
		if saved.ID != edge.ID || saved.ETag == edge.ETag || !uuidPattern.MatchString(saved.ETag) || ok.Header().Get("ETag") != strconv.Quote(saved.ETag) ||
			len(saved.Values) != 1 || !bytes.Equal(saved.Values[field], raw(values[winner])) {
			t.Fatal("winning update returned the wrong value or ETag")
		}
		f.facts(body.SourceID, "", saved)
		f.checkEvents(1, 1, 0)
	})

	for _, tc := range []struct {
		cardinality                      string
		allowSameSource, allowSameTarget bool
	}{
		{"N:M", true, true},
		{"1:N", true, false},
		{"N:1", false, true},
		{"1:1", false, false},
	} {
		t.Run("Cardinality/"+tc.cardinality, func(t *testing.T) {
			f := setup(t, func(link *c.Link) { link.Cardinality = tc.cardinality })
			body := pair(f)
			b, y := c.NewID(), c.NewID()
			f.add(t, f.left, b, "B", "left", nil)
			f.add(t, f.right, y, "Y", "right", nil)
			first := f.create(body)
			f.reject("POST", "", body, "", 409, "constraint_conflict")
			attach := func(source, target string, permitted bool) []c.LinkInstance {
				t.Helper()
				req := c.LinkWriteRequest{SourceID: source, TargetID: target}
				if !permitted {
					f.reject("POST", "", req, "", 409, "constraint_conflict")
					return nil
				}
				return []c.LinkInstance{f.create(req)}
			}
			fromA := append([]c.LinkInstance{first}, attach(body.SourceID, y, tc.allowSameSource)...)
			fromB := attach(b, body.TargetID, tc.allowSameTarget)
			f.facts(body.SourceID, "", fromA...)
			f.facts(b, "", fromB...)
			f.checkEvents(len(fromA)+len(fromB), 0, 0)
		})
	}

	t.Run("ContextDAG", func(t *testing.T) {
		f := setup(t, func(link *c.Link) {
			link.ContextSchemaID, link.TargetSchemaID, link.Topology = link.TargetSchemaID, link.SourceSchemaID, "dag"
		})
		a, b, end := c.NewID(), c.NewID(), c.NewID()
		one, two := c.NewID(), c.NewID()
		f.add(t, f.left, a, "A", "nodes", nil)
		f.add(t, f.left, b, "B", "nodes", nil)
		f.add(t, f.left, end, "C", "nodes", nil)
		f.add(t, f.right, one, "one", "open", nil)
		f.add(t, f.right, two, "two", "closed", nil)
		edge := func(scope, source, target string) c.LinkWriteRequest {
			return c.LinkWriteRequest{SourceID: source, TargetID: target, ContextID: scope}
		}
		f.reject("POST", "", edge("", a, b), "", 422, "invalid_link_context")
		f.reject("POST", "", edge(c.NewID(), a, b), "", 404, "not_found")
		f.set(t, "instance.read", f.right.ID, deny)
		f.reject("POST", "", edge(one, a, b), "", 403, "forbidden")
		f.set(t, "instance.read", f.right.ID, c.Decision{Allow: true, State: "open", ReadFields: []string{"*"},
			RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("open")}})
		f.reject("POST", "", edge(two, a, b), "", 404, "not_found")
		ab := f.create(edge(one, a, b))
		bc := f.create(edge(one, b, end))
		f.reject("POST", "", edge(one, end, a), "", 409, "link_topology_conflict")
		f.reject("POST", "", edge(one, a, a), "", 409, "link_topology_conflict")
		f.facts(end, one)
		f.checkEvents(2, 0, 0)

		// Both the pair constraint and cycle detection are local to the context.
		f.set(t, "instance.read", f.right.ID, allow)
		other := f.create(edge(two, a, b))
		ca := f.create(edge(two, end, a))
		f.reject("POST", "", edge(two, b, end), "", 409, "link_topology_conflict")
		path := "/" + ab.ID
		f.reject("DELETE", path, nil, strconv.Quote(ab.ETag), 422, "invalid_link_context")
		f.reject("DELETE", path+"?contextId="+two, nil, strconv.Quote(ab.ETag), 404, "not_found")
		f.facts(a, one, ab)
		f.facts(b, one, bc)
		f.facts(b, two)
		f.checkEvents(4, 0, 0)
		f.request(t, "DELETE", f.base+path+"?contextId="+one, nil, match(ab), 204, nil)
		f.facts(a, one)
		f.facts(a, two, other)
		f.facts(end, two, ca)
		// Removing A -> B breaks the cycle in the first context.
		reopened := f.create(edge(one, end, a))
		f.facts(end, one, reopened)
		f.checkEvents(5, 0, 1)
	})
}
