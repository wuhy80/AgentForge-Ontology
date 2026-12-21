package data

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedRelationIsolation(t *testing.T) { testManagedRelationIsolation(t, "mysql") }
func TestPostgreSQLManagedRelationIsolation(t *testing.T) {
	testManagedRelationIsolation(t, "postgresql")
}

func testManagedRelationIsolation(t *testing.T, driver string) {
	f := newManagedRelationFixture(t, driver, nil)
	root, a, b := c.NewID(), c.NewID(), c.NewID()
	edgeID := c.NewID()
	// Same table, entity and relation IDs in both tenants. The other tenant
	// associates the same root with a different target.
	for i, tenant := range []string{f.left.TenantID, c.NewID()} {
		left, right := f.left, f.right
		left.TenantID, right.TenantID = tenant, tenant
		f.add(t, left, root, "root", "D", nil)
		f.add(t, right, a, "a", "D", nil)
		f.add(t, right, b, "b", "D", nil)
		target := []string{a, b}[i]
		if _, err := f.engine.DB().ExecContext(t.Context(), managedSQL("INSERT INTO "+quote(linkTableName(f.edge.ID))+" (tenant_id,id,source_id,target_id,etag) VALUES (?,?,?,?,?)", driver == "postgresql"), tenant, edgeID, root, target, c.NewID()); err != nil {
			t.Fatalf("seed overlapping IDs: %T", err)
		}
	}
	q := baseQuery()
	q.From.SchemaID = f.right.ID
	q.Via = &c.LinkTraversal{LinkID: f.edge.ID, InstanceID: root, Direction: "out"}
	if got := f.query(t, q, 200); len(got.Data) != 1 || got.Data[0].ID != a {
		t.Fatal("navigation included another tenant")
	}
	q.Via = nil
	q.Relation = &c.RelationFilter{LinkID: f.edge.ID, Direction: "in", Operator: "not_exists", NeighborSchemaID: f.left.ID}
	if got := f.query(t, q, 200); len(got.Data) != 1 || got.Data[0].ID != b {
		t.Fatal("foreign relation changed anti-join")
	}
	var page struct {
		Data []c.LinkInstance `json:"data"`
	}
	f.call(t, "GET", "/data/links/"+f.edge.ID+"/instances?direction=out&limit=10&instanceId="+root, nil, 200, &page)
	if len(page.Data) != 1 || page.Data[0].TargetID != a || page.Data[0].ID != edgeID {
		t.Fatal("foreign relation in fact list")
	}
	rq := managedRowSpec(f, "out", "")
	checkManagedRowPaths(t, f, rq, [][]string{{root, a}})
	checkManagedRowPaths(t, f, managedRowSpec(f, "in", "left"), sortedReverseBindings(a, b, root))
	rq.Select = nil
	rq.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{{ID: "mPaths", Op: "count"}}}
	got := f.query(t, rq, 200)
	if len(got.AggregateRows) != 1 || string(got.AggregateRows[0].Values["mPaths"]) != "\"1\"" {
		t.Fatal("foreign relation changed path count")
	}
}

func sortedReverseBindings(a, b, root string) [][]string {
	if a < b {
		return [][]string{{a, root}, {b}}
	}
	return [][]string{{b}, {a, root}}
}

func TestPostgreSQLManagedRelationNumericRange(t *testing.T) {
	f := newManagedRelationFixture(t, "postgresql", nil)
	root, target := c.NewID(), c.NewID()
	f.add(t, f.left, root, "root", "D", nil)
	f.add(t, f.right, target, "target", "D", "NaN")
	f.connect(t, c.LinkInstance{SourceID: root, TargetID: target})
	q := baseQuery()
	q.Select = []string{testFieldPrice}
	q.From.SchemaID = f.right.ID
	q.Via = &c.LinkTraversal{LinkID: f.edge.ID, InstanceID: root, Direction: "out"}
	f.query(t, q, 422)
	rq := managedRowSpec(f, "out", "")
	rq.Select = []string{"n1." + testFieldPrice}
	f.query(t, rq, 409)
	rq.Select = nil
	rq.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{{ID: "mSumPrice", Op: "sum", Field: "n1." + testFieldPrice}}}
	f.query(t, rq, 409)
}
