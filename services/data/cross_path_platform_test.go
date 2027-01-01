package data

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestInstancePathPlatforms(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			f := newManagedRelationFixture(t, driver, nil)
			// Equal record IDs are legal in different models and must not be a zero-hop match.
			id := c.NewID()
			f.add(t, f.left, id, "FROM", "left", nil)
			f.add(t, f.right, id, "TO", "right", nil)
			f.connect(t, c.LinkInstance{SourceID: id, TargetID: id})
			path := "/data/links/" + f.edge.ID + "/instance-path?depth=2&instanceId=" + id + "&targetInstanceId=" + id
			forward := path + "&direction=out&schemaId=" + f.left.ID + "&targetSchemaId=" + f.right.ID
			reverse := path + "&direction=in&schemaId=" + f.right.ID + "&targetSchemaId=" + f.left.ID
			for _, tc := range []struct{ url, from, to string }{{forward, f.left.ID, f.right.ID}, {reverse, f.right.ID, f.left.ID}} {
				var result c.LinkNeighborhood
				headers := f.request(t, "GET", tc.url, nil, nil, 200, &result)
				if headers.Get("Cache-Control") != "no-store" || result.PathStatus != "found" || len(result.Nodes) != 2 || len(result.Edges) != 1 ||
					result.Nodes[0].SchemaID != tc.from || result.Nodes[1].SchemaID != tc.to || result.Nodes[1].Depth != 1 || result.Edges[0].LinkID != f.edge.ID {
					t.Fatal("cross-model identity or traversal direction lost")
				}
			}
			for _, op := range []string{"instance.read", "instance.query"} {
				f.set(t, op, f.right.ID, c.Decision{Allow: true, State: "filtered", ReadFields: []string{"*"}, RowFilter: &c.Expression{Op: "ne", Field: testFieldCode, Value: raw("TO")}})
				var result c.LinkNeighborhood
				f.call(t, "GET", forward, nil, 200, &result)
				if result.PathStatus != "unreachable" || len(result.Nodes) != 1 || len(result.Edges) != 0 {
					t.Fatal("hidden target leaked into a visible path")
				}
				f.call(t, "GET", reverse, nil, 404, nil)
				f.set(t, op, f.right.ID, c.Decision{Allow: true, State: "initial", ReadFields: []string{"*"}})
			}
			f.set(t, "link.query", f.edge.ID, c.Decision{})
			f.call(t, "GET", forward, nil, 403, nil)
		})
	}
}
