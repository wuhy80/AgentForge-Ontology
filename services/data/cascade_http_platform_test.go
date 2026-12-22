package data

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedCascadeHTTP(t *testing.T) {
	testManagedCascadeHTTP(t, "mysql")
}

func TestPostgreSQLManagedCascadeHTTP(t *testing.T) {
	testManagedCascadeHTTP(t, "postgresql")
}

// Exercise the actual POST routes over a two-level tree. The grandchild and
// root use the same model, with separate identities and distinct Link gates.
func testManagedCascadeHTTP(t *testing.T, driver string) {
	f := newManagedCascadeFixture(t, driver)
	down, link := f.edge, *f.edge.Link
	down.ID, down.Name, down.Link = c.NewID(), "下级部件", &link
	link.SourceSchemaID, link.TargetSchemaID, link.RequiredOwner = f.right.ID, f.left.ID, false
	f.createLink(t, down)
	h, _ := managedReceiptWorker(t, f, down)
	f.app = NewHandler(h.cfg)
	body := mixedTransactionBody(f)
	body.Operations = append(body.Operations, transactionCreate(f.left.ID, "leaf", "C"))
	body.Links = append(body.Links, c.TransactionLinkCreate{
		LinkID: down.ID, ClientKey: "child", Source: c.TransactionEndpoint{ClientKey: "right"}, Target: c.TransactionEndpoint{ClientKey: "leaf"},
	})
	created := commitMixedTransaction(t, f, body)
	b := managedCascadeBrowser(t, f, created, down)
	showLeaf := func(dept string) {
		d := c.Decision{Allow: true, State: "initial", ReadFields: []string{"*"}, WriteFields: []string{"*"},
			RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(dept)}}
		f.set(t, "instance.query", f.left.ID, d)
	}
	showLeaf("D2")
	b.reject("/preview", struct{}{}, 403, "forbidden_row")
	showLeaf("D1")
	var preview c.CascadeDeletePreview
	b.post("/preview", struct{}{}, 200, &preview)
	if preview.ObjectCount != 3 || preview.LinkCount != 2 || preview.MaxDepth != 2 || len(preview.Objects) != 3 || preview.Confirmation == "" {
		t.Fatal("expected a complete two-level preview")
	}
	for i, node := range preview.Objects {
		if node.ID != created.Results[i].ID || node.Depth != i || i > 0 && node.EdgeID != created.LinkResults[i-1].Instance.ID {
			t.Fatal("wrong preview order or edge identity")
		}
	}
	request := c.CascadeDeleteRequest{IdempotencyKey: c.NewID(), Confirmation: preview.Confirmation}
	b.result("/status", request, c.CascadeDeleteResult{Status: "not_found"})
	showLeaf("D2")
	b.reject("", request, 409, "cascade_changed")
	f.txCounts(t, 2, 1, 1, 3, 5, 1)
	showLeaf("D1")
	b.commit("", request, 3, 2, 0)
	showLeaf("D2")
	b.reject("/status", request, 409, "cascade_changed")
	f.txCounts(t, 0, 0, 0, 6, 10, 2)
}
