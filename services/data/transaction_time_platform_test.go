package data

import (
	"reflect"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedTemporalTransactions(t *testing.T) {
	testManagedTemporalTransactions(t, "mysql")
}

func TestPostgreSQLManagedTemporalTransactions(t *testing.T) {
	testManagedTemporalTransactions(t, "postgresql")
}

func testManagedTemporalTransactions(t *testing.T, driver string) {
	const (
		start  = "2024-01-01T00:00:00.123456Z"
		before = "2024-01-31T23:59:59.999999Z"
		cut    = "2024-02-01T00:00:00.000000Z"
		end    = "2024-03-01T00:00:00.654321Z"
	)
	f := newManagedTransactionFixture(t, driver, func(link *c.Link) {
		link.Temporal, link.Cardinality = true, "N:1"
	})
	validity := managedValidityFixture{f, t, "/data/links/" + f.edge.ID + "/instances"}

	create := mixedTransactionBody(f)
	create.Links[0].ValidFrom = "2024-01-01T08:00:00.123456+08:00"
	create.Links[0].ValidTo = "2024-02-29T19:00:00.654321-05:00"
	initial := commitMixedTransaction(t, f, create)
	old := initial.LinkResults[0].Instance
	if old.ValidFrom != start || old.ValidTo != end {
		t.Fatal("creation receipt lost the UTC microsecond bounds")
	}
	replayMixedTransaction(t, f, create, initial)
	validity.facts("out", old.SourceID, "", old)
	f.txCounts(t, 1, 1, 1, 2, 3, 1)
	validity.checkEvents(1, 0, 0)

	// The second target overlaps the first by one microsecond. Its failure
	// must undo the old edge deletion, the object creation and the first edge.
	source := c.TransactionEndpoint{ID: old.SourceID}
	replace := c.WriteTransactionRequest{
		IdempotencyKey: c.NewID(),
		LinkDeletes:    []c.TransactionLinkDelete{deleteTransactionEdge(initial.LinkResults[0])},
		Operations:     []c.TransactionOperation{transactionCreate(f.right.ID, "new-target", "C")},
		Links: []c.TransactionLinkCreate{
			{LinkID: f.edge.ID, ClientKey: "first", Source: source, Target: c.TransactionEndpoint{ID: old.TargetID}, ValidFrom: start, ValidTo: cut},
			{LinkID: f.edge.ID, ClientKey: "second", Source: source, Target: c.TransactionEndpoint{ClientKey: "new-target"}, ValidFrom: before},
		},
	}
	failed := f.transaction(t, replace, false, 200)
	if !failed.Atomic || failed.Committed || failed.Replayed || failed.Status != "failed" ||
		failed.Error == nil || failed.Error.Code != "link_interval_conflict" || failed.Error.ClientKey != "second" ||
		len(failed.Results)+len(failed.LinkResults)+len(failed.LinkDeleteResults) != 0 {
		t.Fatal("expected an atomic interval conflict on the second edge without partial results")
	}
	replayMixedTransaction(t, f, replace, failed)
	validity.facts("out", old.SourceID, "", old)
	f.txCounts(t, 1, 1, 1, 2, 3, 2)
	validity.checkEvents(1, 0, 0)

	// Adjacent intervals are legal. The same receipt must retain the deleted
	// interval as well as both new intervals, including the open end.
	replace.IdempotencyKey = c.NewID()
	replace.Links[1].ValidFrom = cut
	committed := commitMixedTransaction(t, f, replace)
	first, second := committed.LinkResults[0].Instance, committed.LinkResults[1].Instance
	if !reflect.DeepEqual(committed.LinkDeleteResults[0].Instance, old) ||
		first.ValidFrom != start || first.ValidTo != cut || second.ValidFrom != cut || second.ValidTo != "" {
		t.Fatal("replacement receipt changed the deleted or created intervals")
	}
	replayMixedTransaction(t, f, replace, committed)
	f.transaction(t, create, true, 404)
	validity.facts("out", old.SourceID, before, first)
	validity.facts("out", old.SourceID, cut, second)
	validity.facts("out", old.SourceID, end, second)
	f.txCounts(t, 1, 2, 2, 3, 7, 3)
	validity.checkEvents(3, 0, 1)
}
