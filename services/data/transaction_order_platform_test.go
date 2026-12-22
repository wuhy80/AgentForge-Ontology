package data

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedOrderedTransactions(t *testing.T) {
	testManagedOrderedTransactions(t, "mysql")
}

func TestPostgreSQLManagedOrderedTransactions(t *testing.T) {
	testManagedOrderedTransactions(t, "postgresql")
}

func testManagedOrderedTransactions(t *testing.T, driver string) {
	f := newManagedTransactionFixture(t, driver, func(link *c.Link) { link.Ordered = true })

	// Create targets B, C, D but request membership in D, B, C order.
	create := mixedTransactionBody(f)
	create.Operations = append(create.Operations, transactionCreate(f.right.ID, "c", "C"), transactionCreate(f.right.ID, "d", "D"))
	source := create.Links[0].Source
	create.Links = []c.TransactionLinkCreate{
		{LinkID: f.edge.ID, ClientKey: "edge-d", Source: source, Target: c.TransactionEndpoint{ClientKey: "d"}},
		create.Links[0],
		{LinkID: f.edge.ID, ClientKey: "edge-c", Source: source, Target: c.TransactionEndpoint{ClientKey: "c"}},
	}
	initial := commitMixedTransaction(t, f, create)
	head, middle, tail := initial.LinkResults[0].Instance, initial.LinkResults[1].Instance, initial.LinkResults[2].Instance
	order := managedOrderTest{managedRelationFixture: f, t: t, base: "/data/links/" + f.edge.ID, source: head.SourceID}
	before := order.page("", 200).ETag
	replayMixedTransaction(t, f, create, initial)
	order.check(before, head.ID, middle.ID, tail.ID)
	f.txCounts(t, 1, 3, 3, 4, 7, 1)

	// D is still a member. The duplicate must roll back the deletion of B,
	// the new target E and its append, preserving the original order snapshot.
	existing := c.TransactionEndpoint{ID: head.SourceID}
	replace := c.WriteTransactionRequest{
		IdempotencyKey: c.NewID(),
		LinkDeletes:    []c.TransactionLinkDelete{deleteTransactionEdge(initial.LinkResults[1])},
		Operations:     []c.TransactionOperation{transactionCreate(f.right.ID, "e", "E")},
		Links: []c.TransactionLinkCreate{
			{LinkID: f.edge.ID, ClientKey: "edge-e", Source: existing, Target: c.TransactionEndpoint{ClientKey: "e"}},
			{LinkID: f.edge.ID, ClientKey: "last", Source: existing, Target: c.TransactionEndpoint{ID: head.TargetID}},
		},
	}
	failMixedTransaction(t, f, replace, "constraint_conflict")
	order.check(before, head.ID, middle.ID, tail.ID)
	f.txCounts(t, 1, 3, 3, 4, 7, 2)

	// Rejoining B must create a new edge after E, leaving D and C in place.
	replace.IdempotencyKey = c.NewID()
	replace.Links[1].Target.ID = middle.TargetID
	committed := commitMixedTransaction(t, f, replace)
	added, rejoined := committed.LinkResults[0].Instance, committed.LinkResults[1].Instance
	after := order.page("", 200).ETag
	if after == before || rejoined.ID == middle.ID {
		t.Fatal("replacement reused the old membership or order snapshot")
	}
	replayMixedTransaction(t, f, replace, committed)
	order.check(after, head.ID, tail.ID, added.ID, rejoined.ID)
	f.txCounts(t, 1, 4, 4, 5, 11, 3)
	if f.events(t, "link.created") != 5 || f.events(t, "link.deleted") != 1 || f.events(t, "") != 6 {
		t.Fatal("ordered transactions emitted unexpected membership events")
	}
}
