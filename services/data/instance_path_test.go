package data

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestParseInstancePath(t *testing.T) {
	const link = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const extra = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	a, z := graphVertex{c.NewID(), c.NewID()}, graphVertex{c.NewID(), c.NewID()}
	base := "direction=out&depth=8&schemaId=" + a.schemaID + "&instanceId=" + a.id + "&targetSchemaId=" + z.schemaID + "&targetInstanceId=" + z.id
	parse := func(main, raw string) (instancePathQuery, error) {
		r := httptest.NewRequest("GET", "/data/links/"+main+"/instance-path?"+raw, nil)
		r.SetPathValue("linkId", main)
		return parseInstancePath(r)
	}
	q, err := parse(link, base+"&additionalLinkId="+strings.ToUpper(extra))
	if err != nil || q.depth != 8 || q.direction != "out" || q.anchor != a || q.target != z || !slices.Equal(q.linkIDs, []string{extra, link}) {
		t.Fatalf("normalization failed: %+v %v", q, err)
	}
	if _, err := parse("bad", base); err == nil {
		t.Fatal("invalid main Link accepted")
	}
	for _, raw := range []string{
		strings.Replace(base, "direction=out", "direction=both", 1),
		strings.Replace(base, "depth=8", "depth=0", 1),
		strings.Replace(base, "depth=8", "depth=9", 1),
		strings.Replace(base, "&targetSchemaId="+z.schemaID, "", 1),
		strings.Replace(base, a.id, "not-an-id", 1),
		base + "&targetInstanceId=" + z.id,
		base + "&limit=1", base + "&contextId=" + a.id, base + "&direction=in", base + "&malformed=%ZZ",
		base + "&additionalLinkId=", base + "&additionalLinkId=" + strings.ToUpper(link),
		base + "&additionalLinkId=" + extra + "&additionalLinkId=" + extra,
		base + "&additionalLinkId=" + extra + "&additionalLinkId=" + a.id + "&additionalLinkId=" + z.id + "&additionalLinkId=" + z.schemaID,
	} {
		if _, err := parse(link, raw); err == nil {
			t.Errorf("accepted invalid instance path: %s", raw)
		}
	}
}

func TestInstancePathModelQualifiedTraversal(t *testing.T) {
	links := map[string]*c.Link{
		"ab": {SourceSchemaID: "A", TargetSchemaID: "B"},
		"ba": {SourceSchemaID: "B", TargetSchemaID: "A"},
		"bc": {SourceSchemaID: "B", TargetSchemaID: "C"},
		"cd": {SourceSchemaID: "C", TargetSchemaID: "D"},
	}
	edges := []c.LinkNeighborhoodEdge{
		{LinkID: "ab", SourceID: "same", TargetID: "same"},
		{LinkID: "ba", SourceID: "same", TargetID: "same"},
		{LinkID: "bc", SourceID: "same", TargetID: "other"},
		{LinkID: "cd", SourceID: "same", TargetID: "last"},
	}
	start, middle, goal := graphVertex{"A", "same"}, graphVertex{"B", "same"}, graphVertex{"C", "other"}
	path := func(from, to graphVertex, direction string, depth int) c.LinkNeighborhood {
		return traverseNeighborhood(edges, links, from, to, direction, depth, maxTopologyEdges)
	}
	for _, tc := range []struct {
		from, to      graphVertex
		direction     string
		first, second int
	}{
		{start, goal, "out", 0, 2}, {goal, start, "in", 2, 0},
	} {
		result := path(tc.from, tc.to, tc.direction, 2)
		if result.PathStatus != "found" || result.Truncated ||
			!slices.Equal(result.Nodes, []c.LinkNeighborhoodNode{tc.from.node(0), middle.node(1), tc.to.node(2)}) ||
			!slices.Equal(result.Edges, []c.LinkNeighborhoodEdge{edges[tc.first], edges[tc.second]}) {
			t.Fatalf("model or edge identity lost: %+v", result)
		}
		if result := path(tc.from, tc.to, tc.direction, 1); result.PathStatus != "depth_limit" || len(result.Nodes) != 1 || len(result.Edges) != 0 {
			t.Fatal("inconclusive path returned partial records")
		}
	}
	// C/same is not B/same: the last edge must not connect to the other component.
	if result := path(start, graphVertex{"D", "last"}, "out", 2); result.PathStatus != "unreachable" || len(result.Nodes) != 1 || len(result.Edges) != 0 {
		t.Fatal("IDs from distinct models created a false path or depth limit")
	}
	if result := path(start, start, "out", 1); result.PathStatus != "found" || !slices.Equal(result.Nodes, []c.LinkNeighborhoodNode{start.node(0)}) || len(result.Edges) != 0 {
		t.Fatal("zero-hop path changed identity")
	}
}
