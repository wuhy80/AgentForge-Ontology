package data

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestCompositionGraph(t *testing.T) {
	link := &c.Link{SourceSchemaID: "a", TargetSchemaID: "b"}
	edge := compositionEdge(link, "x", "x")
	if err := validateTopologyEdges([]topologyEdge{edge}, true); err != nil {
		t.Fatal("same instance ID in different models must not form a self-loop")
	}
	if validateTopologyEdges([]topologyEdge{edge, {source: "b/x", target: "a/x"}}, true) == nil ||
		validateTopologyEdges([]topologyEdge{edge, {source: "c/x", target: "b/x"}}, true) == nil ||
		validateTopologyEdges(make([]topologyEdge, maxTopologyEdges+1), true) == nil {
		t.Fatal("accepted cycle, duplicate parent or too many edges")
	}
}

func TestMySQLCompositionOwnership(t *testing.T) {
	f := newTransactionFixture(t)
	tenant, db := f.p.TenantID, f.engine.DB()
	t.Cleanup(func() {
		for _, table := range []string{"af_data_composition_owners", "af_data_composition_locks"} {
			if _, err := db.Exec("DELETE FROM "+table+" WHERE tenant_id=?", tenant); err != nil {
				t.Error(err)
			}
		}
	})
	publish := func(source, target string) c.CurrentDefinition {
		return f.publishTestLink(t, c.Definition{ID: c.NewID(), TenantID: tenant, Kind: c.KindLink, Name: "部件归属",
			Link: &c.Link{SourceSchemaID: source, TargetSchemaID: target, Composition: true, Cardinality: "1:N",
				OnDelete: "restrict", ForwardName: "包含", ReverseName: "所属", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	}
	schema, second := f.current.Definition.ID, f.second.Definition.ID
	first, other, forward, reverse := publish(schema, schema), publish(schema, schema), publish(schema, second), publish(second, schema)
	create := func(link c.CurrentDefinition, whole, part string) *httptest.ResponseRecorder {
		data, _ := json.Marshal(c.LinkWriteRequest{SourceID: whole, TargetID: part})
		r := httptest.NewRequest("POST", "/data/links/"+link.Definition.ID+"/instances", bytes.NewReader(data))
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r.WithContext(platform.WithPrincipal(r.Context(), f.p)))
		return w
	}
	remove := func(edge c.LinkInstance, etag string) int {
		r := httptest.NewRequest("DELETE", "/data/links/"+edge.LinkID+"/instances/"+edge.ID, nil)
		r.Header.Set("If-Match", `"`+etag+`"`)
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r.WithContext(platform.WithPrincipal(r.Context(), f.p)))
		return w.Code
	}
	a, b, d, e := f.create("A"), f.create("B"), f.create("D"), f.create("E")
	w := create(first, a.ID, b.ID)
	if w.Code != 201 {
		t.Fatalf("first claim HTTP %d: %s", w.Code, w.Body.String())
	}
	old := mutationDecode[c.LinkInstance](t, w)
	if create(other, d.ID, b.ID).Code != 409 || create(first, d.ID, d.ID).Code != 409 ||
		create(other, b.ID, d.ID).Code != 201 || create(first, d.ID, a.ID).Code != 409 {
		t.Fatal("cross-Link uniqueness or cycle check failed")
	}
	f.call("DELETE", "/instances/"+a.ID, nil, a.ETag, 409)
	f.call("DELETE", "/instances/"+b.ID, nil, b.ETag, 409)
	if remove(old, c.NewID()) != 412 {
		t.Fatal("stale release allowed")
	}
	move := c.WriteTransactionRequest{IdempotencyKey: c.NewID(),
		LinkDeletes: []c.TransactionLinkDelete{{LinkID: old.LinkID, ClientKey: "old", ID: old.ID, IfMatch: `"` + old.ETag + `"`}},
		Links:       []c.TransactionLinkCreate{{LinkID: other.Definition.ID, ClientKey: "new", Source: c.TransactionEndpoint{ID: d.ID}, Target: c.TransactionEndpoint{ID: b.ID}}}}
	before := f.transactionCounts()
	if result := f.transaction(move, false, 200); result.Committed || result.Error == nil || result.Error.Code != "link_topology_conflict" {
		t.Fatalf("failed transfer did not report conflict: %+v", result.Error)
	}
	before[3]++ // Failed transactions retain only their idempotent receipt.
	if f.transactionCounts() != before || create(other, e.ID, b.ID).Code != 409 {
		t.Fatal("failed transfer leaked changes or released the old owner")
	}
	move.IdempotencyKey, move.Links[0].Source.ID = c.NewID(), e.ID
	result := f.transaction(move, false, 200)
	if !result.Committed || len(result.LinkResults) != 1 || !f.transaction(move, false, 200).Replayed {
		t.Fatalf("atomic transfer or replay failed: %+v", result.Error)
	}
	moved := result.LinkResults[0].Instance
	if remove(moved, moved.ETag) != 204 || create(first, a.ID, b.ID).Code != 201 {
		t.Fatal("release and reclaim failed")
	}
	mixed := f.transaction(mixedLinkRequest(f, forward), false, 200)
	if !mixed.Committed || len(mixed.LinkResults) != 1 {
		t.Fatalf("mixed object and cross-model edge transaction failed: %+v", mixed.Error)
	}
	edge := mixed.LinkResults[0].Instance
	if create(reverse, edge.TargetID, edge.SourceID).Code != 409 {
		t.Fatal("cross-model cycle accepted")
	}
	checkRace := func(left, right func() int) {
		start, results := make(chan struct{}), make(chan int, 2)
		for _, fn := range []func() int{left, right} {
			go func() { <-start; results <- fn() }()
		}
		close(start)
		a, b := <-results, <-results
		if !(a == 201 && b == 409 || a == 409 && b == 201) {
			t.Fatalf("concurrent composition returned %d/%d", a, b)
		}
	}
	x, y, z := f.create("X"), f.create("Y"), f.create("Z")
	checkRace(func() int { return create(first, x.ID, z.ID).Code }, func() int { return create(other, y.ID, z.ID).Code })
	checkRace(func() int { return create(first, x.ID, y.ID).Code }, func() int { return create(other, y.ID, x.ID).Code })
	for _, link := range []c.CurrentDefinition{first, other, forward, reverse} {
		if err := verifyComposition(t.Context(), db, link.Definition, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("DELETE FROM af_data_composition_owners WHERE tenant_id=? AND edge_id=?", tenant, edge.ID); err != nil {
		t.Fatal(err)
	}
	if remove(edge, edge.ETag) != 409 {
		t.Fatal("release accepted a missing owner")
	}
	if err := verifyComposition(t.Context(), db, forward.Definition, false); err == nil {
		t.Fatal("missing owner not detected")
	}
}
