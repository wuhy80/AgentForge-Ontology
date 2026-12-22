package data

import (
	"encoding/json"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedTransactionContexts(t *testing.T) {
	testManagedTransactionContexts(t, "mysql")
}

func TestPostgreSQLManagedTransactionContexts(t *testing.T) {
	testManagedTransactionContexts(t, "postgresql")
}

func testManagedTransactionContexts(t *testing.T, driver string) {
	setup := func(t *testing.T) (*managedRelationFixture, c.WriteTransactionRequest) {
		t.Helper()
		f := newManagedTransactionFixture(t, driver, func(link *c.Link) {
			link.ContextSchemaID, link.TargetSchemaID, link.Topology = link.TargetSchemaID, link.SourceSchemaID, "dag"
		})
		return f, c.WriteTransactionRequest{
			IdempotencyKey: c.NewID(),
			Operations: []c.TransactionOperation{
				transactionCreate(f.left.ID, "a", "A"),
				transactionCreate(f.left.ID, "b", "B"),
				transactionCreate(f.right.ID, "x", "X"),
			},
			Links: []c.TransactionLinkCreate{{
				LinkID: f.edge.ID, ClientKey: "edge-x",
				Source: c.TransactionEndpoint{ClientKey: "a"}, Target: c.TransactionEndpoint{ClientKey: "b"},
				ContextRef: &c.TransactionResultReference{ClientKey: "x"},
			}},
		}
	}

	t.Run("ContextRefCommitAndReplay", func(t *testing.T) {
		f, body := setup(t)
		// A -> B in X and Y, B -> A in Z. Both uniqueness and cycle checks
		// must use the referenced context, independent of operation order.
		body.Operations = append(body.Operations, transactionCreate(f.right.ID, "z", "Z"), transactionCreate(f.right.ID, "y", "Y"))
		y, z := body.Links[0], body.Links[0]
		y.ClientKey, y.ContextRef = "edge-y", &c.TransactionResultReference{ClientKey: "y"}
		z.ClientKey, z.ContextRef = "edge-z", &c.TransactionResultReference{ClientKey: "z"}
		z.Source, z.Target = z.Target, z.Source
		body.Links = append(body.Links, y, z)

		if miss := f.transaction(t, body, true, 200); !miss.Atomic || miss.Status != "not_found" || miss.Committed || miss.Replayed || miss.Error != nil {
			t.Fatal("unexpected receipt before creating the contexts")
		}
		f.txCounts(t, 0, 0, 0, 0, 0, 0)
		out := commitMixedTransaction(t, f, body)
		ids := map[string]string{}
		for _, row := range out.Results {
			ids[row.ClientKey] = row.ID
		}
		client := linkMutationClient{managedRelationFixture: f, t: t, base: "/data/links/" + f.edge.ID + "/instances"}
		for i, result := range out.LinkResults {
			edge := result.Instance
			if edge.ContextID == "" || edge.ContextID != ids[body.Links[i].ContextRef.ClientKey] {
				t.Fatalf("edge %d did not bind the requested context result", i)
			}
			client.facts(edge.SourceID, edge.ContextID, edge)
		}
		client.checkEvents(3, 0, 0)
		f.txCounts(t, 2, 3, 3, 5, 8, 1)

		changed := body
		changed.Links = append([]c.TransactionLinkCreate(nil), body.Links...)
		changed.Links[0].ContextRef = z.ContextRef
		for _, lookup := range []bool{true, false} {
			rejectManagedReceipt(t, f, changed, lookup, 409, "idempotency_conflict")
		}
		replayMixedTransaction(t, f, body, out)
		f.txCounts(t, 2, 3, 3, 5, 8, 1)
	})

	t.Run("InvalidContextRefs", func(t *testing.T) {
		f, body := setup(t)
		for i, tc := range []struct {
			id   string
			ref  *c.TransactionResultReference
			code string
		}{
			{"", nil, "invalid_link_context"},
			{c.NewID(), body.Links[0].ContextRef, "invalid_link_context"},
			{"", &c.TransactionResultReference{}, "invalid_link_context"},
			{"", &c.TransactionResultReference{ClientKey: "missing"}, "invalid_transaction_endpoint"},
			{"", &c.TransactionResultReference{ClientKey: "a"}, "invalid_transaction_endpoint"},
		} {
			body.IdempotencyKey = c.NewID()
			body.Links[0].ContextID, body.Links[0].ContextRef = tc.id, tc.ref
			rejectManagedReceipt(t, f, body, true, 422, tc.code)
			f.txCounts(t, 0, 0, 0, 0, 0, i)
			failMixedTransaction(t, f, body, tc.code)
			f.txCounts(t, 0, 0, 0, 0, 0, i+1)
		}
	})

	t.Run("SameContextCycleRollback", func(t *testing.T) {
		f, body := setup(t)
		reverse := body.Links[0]
		reverse.ClientKey = "reverse"
		reverse.Source, reverse.Target = reverse.Target, reverse.Source
		body.Links = append(body.Links, reverse)
		failed := f.transaction(t, body, false, 200)
		if !failed.Atomic || failed.Committed || failed.Replayed || failed.Status != "failed" ||
			failed.Error == nil || failed.Error.Code != "link_topology_conflict" || failed.Error.ClientKey != reverse.ClientKey ||
			len(failed.Results)+len(failed.LinkResults)+len(failed.LinkDeleteResults) != 0 {
			t.Fatal("expected the reverse edge to roll back the entire DAG transaction")
		}
		replayMixedTransaction(t, f, body, failed)
		f.txCounts(t, 0, 0, 0, 0, 0, 1)
	})

	allow := c.Decision{Allow: true, State: "initial", ReadFields: []string{"*"}, WriteFields: []string{"*"}}
	dept := func(value string) c.Decision {
		d := allow
		d.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(value)}
		return d
	}
	t.Run("FailedReceiptAfterContextLoss", func(t *testing.T) {
		f, body := setup(t)
		contextRow := commitObjectTransaction(t, f, c.WriteTransactionRequest{
			IdempotencyKey: c.NewID(), Operations: body.Operations[2:],
		}, "created")[0]
		body.Operations = body.Operations[:2]
		body.Links[0].ContextID, body.Links[0].ContextRef = contextRow.ID, nil
		reverse := body.Links[0]
		reverse.ClientKey = "reverse"
		reverse.Source, reverse.Target = reverse.Target, reverse.Source
		body.Links = append(body.Links, reverse)
		first := f.transaction(t, body, false, 200)
		if first.Status != "failed" || first.Error == nil || first.Error.Code != "link_topology_conflict" ||
			first.Replayed || first.Committed || len(first.Results)+len(first.LinkResults)+len(first.LinkDeleteResults) != 0 {
			t.Fatal("expected a minimal failed receipt")
		}
		f.set(t, "instance.read", f.right.ID, dept("D2"))
		replayMixedTransaction(t, f, body, first)
		f.txCounts(t, 0, 1, 0, 1, 1, 2)
		f.set(t, "instance.read", f.right.ID, allow)
		commitObjectTransaction(t, f, c.WriteTransactionRequest{
			IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{{
				SchemaID: f.right.ID, Operation: "delete", ClientKey: "drop-context",
				ID: contextRow.ID, IfMatch: strconv.Quote(contextRow.ETag),
			}},
		}, "deleted")
		replayMixedTransaction(t, f, body, first)
		f.txCounts(t, 0, 0, 0, 2, 2, 3)
	})
	t.Run("ContextReadRollback", func(t *testing.T) {
		f, body := setup(t)
		f.set(t, "instance.read", f.right.ID, c.Decision{})
		failMixedTransaction(t, f, body, "forbidden")
		f.txCounts(t, 0, 0, 0, 0, 0, 1)

		body.IdempotencyKey = c.NewID()
		f.set(t, "instance.read", f.right.ID, dept("D2"))
		failMixedTransaction(t, f, body, "forbidden_row")
		f.set(t, "instance.read", f.right.ID, allow)
		if got := f.transaction(t, body, false, 200); !got.Replayed || got.Committed || got.Error == nil || got.Error.Code != "forbidden_row" {
			t.Fatal("restoring context access changed the failed receipt")
		}
		f.txCounts(t, 0, 0, 0, 0, 0, 2)
	})

	t.Run("ContextReadRevocation", func(t *testing.T) {
		f, body := setup(t)
		out := commitMixedTransaction(t, f, body)
		row, edge := out.Results[2], out.LinkResults[0].Instance
		denyRecovery := func(decision c.Decision, status int, code string) {
			t.Helper()
			f.set(t, "instance.read", f.right.ID, decision)
			for _, lookup := range []bool{true, false} {
				rejectManagedReceipt(t, f, body, lookup, status, code, row.ID, row.ETag, edge.ID, edge.ETag, edge.SourceID, edge.TargetID)
			}
		}
		denyRecovery(c.Decision{}, 403, "forbidden")
		f.set(t, "instance.read", f.right.ID, dept("D1"))
		replayMixedTransaction(t, f, body, out)
		f.txCounts(t, 2, 1, 1, 3, 4, 1)

		move := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{{
			SchemaID: row.SchemaID, ClientKey: "move", Operation: "update", ID: row.ID,
			IfMatch: strconv.Quote(row.ETag), Values: map[string]json.RawMessage{testFieldDept: raw("D2")},
		}}}
		commitMixedTransaction(t, f, move)
		// D1 sees only the historical context. D2 sees only the current row.
		denyRecovery(dept("D1"), 404, "not_found")
		denyRecovery(dept("D2"), 403, "forbidden_row")
		f.set(t, "instance.read", f.right.ID, allow)
		replayMixedTransaction(t, f, body, out)
		f.txCounts(t, 2, 1, 1, 4, 5, 2)
	})
}
