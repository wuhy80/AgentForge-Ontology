package data

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedContextReads(t *testing.T)      { testManagedContextReads(t, "mysql") }
func TestPostgreSQLManagedContextReads(t *testing.T) { testManagedContextReads(t, "postgresql") }

func testManagedContextReads(t *testing.T, driver string) {
	f := newManagedRelationFixture(t, driver, func(link *c.Link) {
		link.ContextSchemaID, link.TargetSchemaID, link.Topology = link.TargetSchemaID, link.SourceSchemaID, "dag"
	})
	root, a, b := c.NewID(), c.NewID(), c.NewID()
	one, two := c.NewID(), c.NewID()
	f.add(t, f.left, root, "root", "D", nil)
	f.add(t, f.left, a, "a", "D", nil)
	f.add(t, f.left, b, "b", "D", nil)
	f.add(t, f.right, one, "one", "open", nil)
	f.add(t, f.right, two, "two", "closed", nil)
	f.connect(t, c.LinkInstance{SourceID: root, TargetID: a, ContextID: one})
	f.connect(t, c.LinkInstance{SourceID: root, TargetID: b, ContextID: two})
	q := baseQuery()
	q.From.SchemaID = f.left.ID
	q.Via = &c.LinkTraversal{LinkID: f.edge.ID, InstanceID: root, Direction: "out"}
	f.query(t, q, 422)
	facts := "/data/links/" + f.edge.ID + "/instances?direction=out&limit=10&instanceId=" + root + "&contextId="
	for id, want := range map[string]string{one: a, two: b} {
		q.Via.ContextID = id
		result := f.query(t, q, 200)
		if len(result.Data) != 1 || result.Data[0].ID != want {
			t.Fatal("traversal crossed context boundary")
		}
		var list struct {
			Data []c.LinkInstance `json:"data"`
		}
		f.call(t, "GET", facts+id, nil, 200, &list)
		if len(list.Data) != 1 || list.Data[0].ContextID != id || list.Data[0].TargetID != want {
			t.Fatal("link facts crossed context boundary")
		}
	}
	f.set(t, "instance.read", f.right.ID, c.Decision{Allow: true, ReadFields: []string{"*"}, State: c.NewID(), RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("open")}})
	q.Via.ContextID = two
	f.query(t, q, 404)
	f.call(t, "GET", facts+two, nil, 404, nil)
	q.Via.ContextID = one
	f.query(t, q, 200)
	f.set(t, "instance.read", f.right.ID, c.Decision{})
	f.query(t, q, 403)
	f.call(t, "GET", facts+one, nil, 403, nil)
}
