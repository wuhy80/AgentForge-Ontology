package data

import (
	"encoding/json"
	"reflect"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedTransactionDeleteAccess(t *testing.T) {
	testManagedTransactionDeleteAccess(t, "mysql")
}

func TestPostgreSQLManagedTransactionDeleteAccess(t *testing.T) {
	testManagedTransactionDeleteAccess(t, "postgresql")
}

func testManagedTransactionDeleteAccess(t *testing.T, driver string) {
	f := newManagedTransactionFixture(t, driver, nil)
	created := commitMixedTransaction(t, f, mixedTransactionBody(f))
	edge := created.LinkResults[0]
	// Keep the grant and its digest fixed. Only the live endpoint moves
	// outside D1, while both snapshots in the delete receipt stay visible.
	read := c.Decision{
		Allow: true, State: "initial", ReadFields: []string{"*"},
		RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")},
	}
	f.set(t, "instance.read", f.left.ID, read)
	f.set(t, "instance.read", f.right.ID, read)
	body := c.WriteTransactionRequest{
		IdempotencyKey: c.NewID(),
		LinkDeletes:    []c.TransactionLinkDelete{deleteTransactionEdge(edge)},
	}
	deleted := commitMixedTransaction(t, f, body)
	if !reflect.DeepEqual(deleted.LinkDeleteResults[0].Instance, edge.Instance) {
		t.Fatal("delete receipt changed the original edge identity")
	}
	replayMixedTransaction(t, f, body, deleted)
	f.txCounts(t, 1, 1, 0, 2, 4, 2)

	move := func(row c.WriteResult, dept string) c.WriteResult {
		t.Helper()
		change := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{{
			SchemaID: row.SchemaID, ClientKey: "move", Operation: "update", ID: row.ID,
			IfMatch: strconv.Quote(row.ETag), Values: map[string]json.RawMessage{testFieldDept: raw(dept)},
		}}}
		return commitMixedTransaction(t, f, change).Results[0]
	}
	for _, endpoint := range created.Results {
		hidden := move(endpoint, "D2")
		f.call(t, "GET", "/data/schemas/"+hidden.SchemaID+"/instances/"+hidden.ID, nil, 404, nil)
		for _, lookup := range []bool{true, false} {
			rejectManagedReceipt(t, f, body, lookup, 403, "forbidden_row",
				edge.Instance.ID, edge.Instance.ETag, edge.Instance.SourceID, edge.Instance.TargetID)
		}
		restored := move(hidden, "D1")
		checkTransactionObject(t, f, restored)
		replayMixedTransaction(t, f, body, deleted)
	}
	f.txCounts(t, 1, 1, 0, 6, 8, 6)
}

func TestPostgreSQLManagedCompositionRejection(t *testing.T) {
	for _, feature := range []string{"cascadeWithoutComposition", "cascadeWithOrdering"} {
		t.Run(feature, func(t *testing.T) {
			f := newManagedTransactionFixture(t, "postgresql", func(link *c.Link) { link.Cardinality = "1:N" })
			// Only the worker sees an invalid cascade definition. Keep the ordinary
			// tables and their original metadata available for recovery.
			simulated := &managedRelationFixture{
				managedReadFixture: &managedReadFixture{engine: f.engine, d: f.left},
				left:               f.left, right: f.right, edge: f.edge,
			}
			link := *f.edge.Link
			link.Composition = feature == "cascadeWithOrdering"
			link.Ordered = feature == "cascadeWithOrdering"
			link.CascadeDeleteParts = true
			simulated.edge.Link = &link
			worker, _ := managedReceiptWorker(t, simulated)
			simulated.app = NewHandler(worker.cfg)

			body := mixedTransactionBody(f)
			const code = "invalid_link_topology"
			rejectManagedReceipt(t, simulated, body, true, 422, code)
			f.txCounts(t, 0, 0, 0, 0, 0, 0)
			failed := simulated.transaction(t, body, false, 200)
			checkManagedReceipt(t, body, failed, code)
			f.txCounts(t, 0, 0, 0, 0, 0, 1)
			replayManagedReceipt(t, simulated, body, failed)
			// Even when the ordinary definition would allow the same writes,
			// the original key must still return the terminal rejection.
			replayManagedReceipt(t, f, body, failed)
			f.txCounts(t, 0, 0, 0, 0, 0, 1)
		})
	}
}
