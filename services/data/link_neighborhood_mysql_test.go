package data

import (
	"context"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func assertNeighborhoodPath(t *testing.T, result c.LinkNeighborhood, status, direction string, ids ...string) {
	t.Helper()
	if result.PathStatus != status || len(result.Nodes) != len(ids) || len(result.Edges) != len(ids)-1 || result.Truncated {
		t.Fatalf("expected %s with %d path nodes; got %s with %d nodes, %d edges, truncated=%v", status, len(ids), result.PathStatus, len(result.Nodes), len(result.Edges), result.Truncated)
	}
	for i, id := range ids {
		if result.Nodes[i].ID != id || result.Nodes[i].Depth != i {
			t.Fatalf("wrong path node or depth at position %d", i)
		}
		if i == 0 {
			continue
		}
		from, to := ids[i-1], id
		if direction == "in" {
			from, to = to, from
		}
		if edge := result.Edges[i-1]; edge.SourceID != from || edge.TargetID != to {
			t.Fatalf("wrong physical orientation for %s path edge %d", direction, i)
		}
	}
}

func TestMySQLManagedLinkNeighborhood(t *testing.T) {
	f, link := newTransactionLinkTopologyFixture(t, "N:M", "dag")
	anchor, hidden, alternate, leaf := f.create("ANCHOR"), f.create("HIDDEN"), f.create("ALTERNATE"), f.create("LEAF")
	body := c.WriteTransactionRequest{IdempotencyKey: c.NewID()}
	for _, edge := range [][3]string{{"a", anchor.ID, hidden.ID}, {"b", hidden.ID, leaf.ID}, {"c", anchor.ID, alternate.ID}, {"d", alternate.ID, leaf.ID}} {
		body.Links = append(body.Links, c.TransactionLinkCreate{LinkID: link.Definition.ID, ClientKey: edge[0],
			Source: c.TransactionEndpoint{ID: edge[1]}, Target: c.TransactionEndpoint{ID: edge[2]}})
	}
	if result := f.transaction(body, false, 200); !result.Committed {
		t.Fatalf("fixture edges failed: %+v", result.Error)
	}
	get := func(id, direction, bounds string, status int) c.LinkNeighborhood {
		t.Helper()
		r := httptest.NewRequest("GET", "/data/links/"+link.Definition.ID+"/neighborhood?instanceId="+id+"&direction="+direction+bounds, nil)
		r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("unexpected neighborhood status: %d %s", w.Code, w.Body)
		}
		if status != 200 {
			return c.LinkNeighborhood{}
		}
		return mutationDecode[c.LinkNeighborhood](t, w)
	}
	out := get(anchor.ID, "out", "&depth=2&limit=10", 200)
	if out.PathStatus != "" || len(out.Nodes) != 4 || len(out.Edges) != 4 || out.Nodes[3].ID != leaf.ID || out.Nodes[3].Depth != 2 {
		t.Fatalf("DAG merge did not preserve edges and deduplicate nodes: %+v", out)
	}
	if bounded := get(anchor.ID, "out", "&depth=1&limit=1", 200); len(bounded.Nodes) != 2 || !bounded.Truncated {
		t.Fatal("node budget not applied")
	}
	if bounded := get(anchor.ID, "out", "&depth=1&limit=10", 200); len(bounded.Nodes) != 3 || bounded.Truncated {
		t.Fatal("depth budget not applied")
	}
	filter := &c.Expression{Op: "ne", Field: testFieldCode, Value: raw("HIDDEN")}
	f.policy["instance.query"] = c.Decision{Allow: true, State: "filtered", ReadFields: []string{"*"}, RowFilter: filter}
	out = get(leaf.ID, "in", "&depth=2&limit=10", 200)
	if len(out.Nodes) != 3 || len(out.Edges) != 2 || out.Nodes[1].ID != alternate.ID || out.Nodes[2].ID != anchor.ID {
		t.Fatalf("reverse traversal included hidden neighbor or lost visible alternate path: %+v", out)
	}
	get(hidden.ID, "in", "&depth=2&limit=10", 404)
	get(anchor.ID, "out", "&depth=9&limit=10", 422)
	to := "&depth=2&limit=10&targetInstanceId="
	assertNeighborhoodPath(t, get(anchor.ID, "out", to+leaf.ID, 200), "found", "out", anchor.ID, alternate.ID, leaf.ID)
	assertNeighborhoodPath(t, get(leaf.ID, "in", to+anchor.ID, 200), "found", "in", leaf.ID, alternate.ID, anchor.ID)
	assertNeighborhoodPath(t, get(anchor.ID, "out", to+anchor.ID, 200), "found", "out", anchor.ID)
	assertNeighborhoodPath(t, get(leaf.ID, "out", to+anchor.ID, 200), "unreachable", "out", leaf.ID)
	assertNeighborhoodPath(t, get(anchor.ID, "out", "&depth=1&limit=10&targetInstanceId="+leaf.ID, 200), "depth_limit", "out", anchor.ID)
	for _, id := range []string{hidden.ID, c.NewID()} {
		assertNeighborhoodPath(t, get(anchor.ID, "out", to+id, 200), "unreachable", "out", anchor.ID)
	}
	get(hidden.ID, "out", to+hidden.ID, 404)
	alternative := f.addLinkDefinition(t, "1:N", "tree")
	extra := "&depth=4&limit=10&additionalLinkId=" + alternative.Definition.ID
	fresh := f.create("MORE")
	more := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Links: []c.TransactionLinkCreate{
		{LinkID: alternative.Definition.ID, ClientKey: "follow", Source: c.TransactionEndpoint{ID: leaf.ID}, Target: c.TransactionEndpoint{ID: fresh.ID}},
		{LinkID: alternative.Definition.ID, ClientKey: "parallel", Source: c.TransactionEndpoint{ID: anchor.ID}, Target: c.TransactionEndpoint{ID: alternate.ID}},
		{LinkID: alternative.Definition.ID, ClientKey: "loop-back", Source: c.TransactionEndpoint{ID: fresh.ID}, Target: c.TransactionEndpoint{ID: anchor.ID}},
	}}
	if !f.transaction(more, false, 200).Committed {
		t.Fatal("second hierarchy fixture failed")
	}
	out = get(anchor.ID, "out", extra, 200)
	if len(out.Nodes) != 4 || out.Nodes[3].ID != fresh.ID || out.Nodes[3].Depth != 3 || len(out.Edges) != 5 {
		t.Fatal("cross-link traversal lost a parallel edge, crossed a hidden node or repeated a node")
	}
	counts := map[string]int{}
	for _, edge := range out.Edges {
		counts[edge.LinkID]++
	}
	if counts[link.Definition.ID] != 2 || counts[alternative.Definition.ID] != 3 {
		t.Fatal("incorrect relationship identity on merged edges")
	}
	path := get(anchor.ID, "out", extra+"&targetInstanceId="+fresh.ID, 200)
	assertNeighborhoodPath(t, path, "found", "out", anchor.ID, alternate.ID, leaf.ID, fresh.ID)
	if !slices.Contains([]string{link.Definition.ID, alternative.Definition.ID}, path.Edges[0].LinkID) ||
		path.Edges[1].LinkID != link.Definition.ID || path.Edges[2].LinkID != alternative.Definition.ID {
		t.Fatal("merged path lost relationship IDs")
	}
	get(anchor.ID, "out", extra+"&additionalLinkId="+alternative.Definition.ID, 422)
	get(anchor.ID, "out", extra+strings.Repeat("&additionalLinkId="+c.NewID(), 3), 422)
	previous := f.core.cfg.Authorizer
	checks := 0
	f.core.cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if req.Operation == "link.query" && req.ResourceID == alternative.Definition.ID {
			checks++
			if checks >= 2 {
				return c.Decision{Allow: false}, nil
			}
		}
		return previous.Authorize(ctx, p, req)
	})
	f.handler = NewHandler(f.core.cfg)
	get(anchor.ID, "out", extra, 403)
	if checks != 2 {
		t.Fatal("additional relationship permission was not checked before delivery")
	}
	get(anchor.ID, "out", extra, 403)
	get(anchor.ID, "out", extra+"&targetInstanceId="+fresh.ID, 403)
}
