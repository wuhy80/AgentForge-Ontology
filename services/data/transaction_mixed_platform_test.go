package data

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedMixedTransactions(t *testing.T) {
	testManagedMixedTransactions(t, "mysql")
}

func TestPostgreSQLManagedMixedTransactions(t *testing.T) {
	testManagedMixedTransactions(t, "postgresql")
}

func mixedTransactionBody(f *managedRelationFixture) c.WriteTransactionRequest {
	return c.WriteTransactionRequest{
		IdempotencyKey: c.NewID(),
		Operations: []c.TransactionOperation{
			transactionCreate(f.left.ID, "left", "A"),
			transactionCreate(f.right.ID, "right", "B"),
		},
		Links: []c.TransactionLinkCreate{{
			LinkID: f.edge.ID, ClientKey: "edge",
			Source: c.TransactionEndpoint{ClientKey: "left"}, Target: c.TransactionEndpoint{ClientKey: "right"},
		}},
	}
}

func commitMixedTransaction(t *testing.T, f *managedRelationFixture, body c.WriteTransactionRequest) c.WriteTransactionResult {
	t.Helper()
	out := f.transaction(t, body, false, 200)
	if !out.Atomic || !out.Committed || out.Replayed || out.Status != "committed" || out.Error != nil ||
		len(out.Results) != len(body.Operations) || len(out.LinkResults) != len(body.Links) || len(out.LinkDeleteResults) != len(body.LinkDeletes) {
		t.Fatal("expected a complete first commit of the mixed transaction")
	}
	ids := map[string]string{}
	for i, row := range out.Results {
		op := body.Operations[i]
		if row.ClientKey != op.ClientKey || row.SchemaID != op.SchemaID || !uuidPattern.MatchString(row.ID) || op.ID != "" && row.ID != op.ID {
			t.Fatalf("unexpected transaction object identity at position %d", i)
		}
		if op.Operation == "delete" {
			if row.Outcome != "deleted" || row.ETag != "" || len(row.Values) != 0 {
				t.Fatal("unexpected object deletion result")
			}
		} else if !uuidPattern.MatchString(row.ETag) || op.Operation == "create" && row.Outcome != "created" || op.Operation == "update" && row.Outcome != "updated" {
			t.Fatalf("unexpected object outcome or ETag at position %d", i)
		}
		ids[op.ClientKey] = row.ID
	}
	endpoint := func(ref c.TransactionEndpoint) string {
		if ref.ClientKey != "" {
			return ids[ref.ClientKey]
		}
		return ref.ID
	}
	for i, result := range out.LinkResults {
		req, edge := body.Links[i], result.Instance
		if result.ClientKey != req.ClientKey || edge.LinkID != req.LinkID || !uuidPattern.MatchString(edge.ID) || !uuidPattern.MatchString(edge.ETag) ||
			edge.SourceID != endpoint(req.Source) || edge.TargetID != endpoint(req.Target) || edge.Values != nil {
			t.Fatalf("unexpected transaction Link result at position %d", i)
		}
	}
	for i, result := range out.LinkDeleteResults {
		req, edge := body.LinkDeletes[i], result.Instance
		if result.ClientKey != req.ClientKey || edge.LinkID != req.LinkID || edge.ID != req.ID || strconv.Quote(edge.ETag) != req.IfMatch || edge.Values != nil {
			t.Fatalf("unexpected transaction Link deletion at position %d", i)
		}
	}
	return out
}

func replayMixedTransaction(t *testing.T, f *managedRelationFixture, body c.WriteTransactionRequest, want c.WriteTransactionResult) {
	t.Helper()
	want.Replayed = true
	for _, lookup := range []bool{true, false} {
		if got := f.transaction(t, body, lookup, 200); !reflect.DeepEqual(got, want) {
			t.Fatalf("mixed receipt changed on recovery (lookup=%t)", lookup)
		}
	}
}

func failMixedTransaction(t *testing.T, f *managedRelationFixture, body c.WriteTransactionRequest, code string) {
	t.Helper()
	out := f.transaction(t, body, false, 200)
	if !out.Atomic || out.Committed || out.Replayed || out.Status != "failed" || out.Error == nil || out.Error.Code != code ||
		len(out.Results)+len(out.LinkResults)+len(out.LinkDeleteResults) != 0 {
		t.Fatalf("expected a durable %s failure without partial results", code)
	}
	replayMixedTransaction(t, f, body, out)
}

func testManagedMixedTransactions(t *testing.T, driver string) {
	allow := c.Decision{Allow: true, State: "initial", ReadFields: []string{"*"}, WriteFields: []string{"*"}}
	deny := c.Decision{State: "initial"}
	read := func(t *testing.T, f *managedRelationFixture, row c.WriteResult) c.Instance {
		t.Helper()
		var actual c.Instance
		headers := f.request(t, "GET", "/data/schemas/"+row.SchemaID+"/instances/"+row.ID, nil, nil, 200, &actual)
		if actual.ID != row.ID || actual.SchemaID != row.SchemaID || actual.ETag != row.ETag || headers.Get("ETag") != strconv.Quote(row.ETag) {
			t.Fatal("committed object identity or ETag differs from the transaction result")
		}
		return actual
	}
	facts := func(t *testing.T, f *managedRelationFixture, source string, want ...c.LinkInstance) {
		t.Helper()
		var page temporalPage
		f.call(t, "GET", "/data/links/"+f.edge.ID+"/instances?direction=out&limit=10&instanceId="+source, nil, 200, &page)
		if page.HasMore || len(page.Data) != len(want) {
			t.Fatal("unexpected mixed transaction fact count")
		}
		for i := range want {
			if !reflect.DeepEqual(page.Data[i], want[i]) {
				t.Fatal("unexpected persisted Link identity, ETag or values")
			}
		}
	}

	t.Run("EndpointReferencesAndRecovery", func(t *testing.T) {
		f := newManagedTransactionFixture(t, driver, nil)
		body := mixedTransactionBody(f)
		body.Operations[1].ValueRefs = map[string]c.TransactionResultReference{testRefID: {ClientKey: "left"}}
		body.Operations[1].Values[testFieldPrice] = raw("900719925474099.123")
		if miss := f.transaction(t, body, true, 200); !miss.Atomic || miss.Status != "not_found" || miss.Committed || miss.Replayed || miss.Error != nil {
			t.Fatal("unexpected status before the first mixed submission")
		}
		f.txCounts(t, 0, 0, 0, 0, 0, 0)
		out := commitMixedTransaction(t, f, body)
		left, right := out.Results[0], out.Results[1]
		actual := read(t, f, right)
		for _, values := range []map[string]json.RawMessage{right.Values, actual.Values} {
			if !bytes.Equal(values[testRefID], raw(left.ID)) || !bytes.Equal(values[testFieldPrice], body.Operations[1].Values[testFieldPrice]) {
				t.Fatal("object reference or exact decimal differed from the committed result")
			}
		}
		facts(t, f, left.ID, out.LinkResults[0].Instance)
		f.txCounts(t, 1, 1, 1, 2, 3, 1)
		replayMixedTransaction(t, f, body, out)
		changed := body
		changed.Links = []c.TransactionLinkCreate{body.Links[0]}
		changed.Links[0].Target = c.TransactionEndpoint{ID: right.ID}
		for _, lookup := range []bool{true, false} {
			f.transaction(t, changed, lookup, 409)
		}
		f.txCounts(t, 1, 1, 1, 2, 3, 1)

		// Resolve an existing upsert target by its unique key. Both the new
		// object's reference and the Link must use that target's actual ID.
		next := mixedTransactionBody(f)
		next.Operations[0] = c.TransactionOperation{
			SchemaID: f.left.ID, ClientKey: "left", Operation: "upsert", IfMatch: strconv.Quote(left.ETag),
			Match:  &c.WriteMatch{IndexID: f.left.Schema.Indexes[0].ID, Values: map[string]json.RawMessage{testFieldCode: raw("A")}},
			Values: map[string]json.RawMessage{testFieldDept: raw("D2")},
		}
		next.Operations[1] = transactionCreate(f.right.ID, "right", "C")
		next.Operations[1].ValueRefs = body.Operations[1].ValueRefs
		updated := commitMixedTransaction(t, f, next)
		parent, child := updated.Results[0], updated.Results[1]
		if parent.Outcome != "updated" || parent.ID != left.ID || parent.ETag == left.ETag ||
			!bytes.Equal(read(t, f, parent).Values[testFieldDept], raw("D2")) || !bytes.Equal(read(t, f, child).Values[testRefID], raw(left.ID)) {
			t.Fatal("upsert did not reuse the matched endpoint")
		}
		replayMixedTransaction(t, f, next, updated)
		f.txCounts(t, 1, 2, 2, 4, 6, 2)

		// The old receipt must pass both the historical and current endpoint policies.
		for _, tc := range []struct {
			dept   string
			status int
		}{{"D1", 404}, {"D2", 403}} {
			decision := allow
			decision.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(tc.dept)}
			f.set(t, "instance.read", f.left.ID, decision)
			f.transaction(t, body, true, tc.status)
		}
		f.set(t, "instance.read", f.left.ID, allow)
		narrow := allow
		narrow.ReadFields = []string{testFieldCode}
		f.set(t, "instance.create", f.right.ID, narrow)
		projected := f.transaction(t, body, true, 200)
		if !projected.Replayed || !projected.Committed || len(projected.Results) != 2 || len(projected.Results[1].Values) != 1 ||
			!bytes.Equal(projected.Results[1].Values[testFieldCode], raw("B")) {
			t.Fatal("recovery ignored the narrowed field projection")
		}
		f.set(t, "instance.create", f.right.ID, allow)
		f.set(t, "link.create", f.edge.ID, deny)
		for _, lookup := range []bool{true, false} {
			f.transaction(t, body, lookup, 403)
		}
		f.set(t, "link.create", f.edge.ID, allow)
		replayMixedTransaction(t, f, body, out)
		f.txCounts(t, 1, 2, 2, 4, 6, 2)
	})

	t.Run("ReplaceAndDeleteEndpoint", func(t *testing.T) {
		f := newManagedTransactionFixture(t, driver, func(link *c.Link) { link.Cardinality = "1:1" })
		initial := commitMixedTransaction(t, f, mixedTransactionBody(f))
		left, right := initial.Results[0], initial.Results[1]
		old := initial.LinkResults[0]
		remove := c.TransactionOperation{SchemaID: f.right.ID, ClientKey: "remove", Operation: "delete", ID: right.ID, IfMatch: strconv.Quote(right.ETag)}
		// A delete must not silently remove a referencing Link. Even a later
		// create in the same request cannot bypass the endpoint restriction.
		blocked := c.WriteTransactionRequest{
			IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{remove},
			Links: []c.TransactionLinkCreate{{LinkID: f.edge.ID, ClientKey: "reconnect",
				Source: c.TransactionEndpoint{ID: left.ID}, Target: c.TransactionEndpoint{ID: right.ID}}},
		}
		failMixedTransaction(t, f, blocked, "link_restrict")
		f.txCounts(t, 1, 1, 1, 2, 3, 2)

		replace := func() c.WriteTransactionRequest {
			return c.WriteTransactionRequest{
				IdempotencyKey: c.NewID(),
				LinkDeletes:    []c.TransactionLinkDelete{deleteTransactionEdge(old)},
				Operations:     []c.TransactionOperation{transactionCreate(f.right.ID, "new", "C")},
				Links: []c.TransactionLinkCreate{{LinkID: f.edge.ID, ClientKey: "replacement",
					Source: c.TransactionEndpoint{ID: left.ID}, Target: c.TransactionEndpoint{ClientKey: "new"}}},
			}
		}
		stale := replace()
		stale.LinkDeletes[0].IfMatch = strconv.Quote(c.NewID())
		failMixedTransaction(t, f, stale, "precondition_failed")
		f.txCounts(t, 1, 1, 1, 2, 3, 3)
		// The old edge has already been deleted when the new object's unique
		// key fails. The savepoint must restore the old edge and its ETag.
		duplicate := replace()
		duplicate.Operations[0].Values[testFieldCode] = raw("B")
		failMixedTransaction(t, f, duplicate, "constraint_conflict")
		f.txCounts(t, 1, 1, 1, 2, 3, 4)
		facts(t, f, left.ID, old.Instance)
		read(t, f, right)

		body := replace()
		out := commitMixedTransaction(t, f, body)
		next := out.LinkResults[0]
		if !reflect.DeepEqual(out.LinkDeleteResults[0].Instance, old.Instance) || next.Instance.ID == old.Instance.ID || next.Instance.TargetID == right.ID {
			t.Fatal("one-to-one replacement lost the original edge or reused its identity")
		}
		facts(t, f, left.ID, next.Instance)
		replayMixedTransaction(t, f, body, out)
		f.txCounts(t, 1, 2, 1, 3, 6, 5)

		// Removing the new edge first permits deleting its target in the same
		// transaction. A stale object ETag must restore the edge as well.
		target := out.Results[0]
		remove.ID, remove.IfMatch = target.ID, strconv.Quote(right.ETag)
		deletion := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), LinkDeletes: []c.TransactionLinkDelete{deleteTransactionEdge(next)},
			Operations: []c.TransactionOperation{remove}}
		failMixedTransaction(t, f, deletion, "precondition_failed")
		facts(t, f, left.ID, next.Instance)
		f.txCounts(t, 1, 2, 1, 3, 6, 6)
		deletion.IdempotencyKey = c.NewID()
		deletion.Operations[0].IfMatch = strconv.Quote(target.ETag)
		deleted := commitMixedTransaction(t, f, deletion)
		if !reflect.DeepEqual(deleted.LinkDeleteResults[0].Instance, next.Instance) {
			t.Fatal("deleted edge identity changed")
		}
		facts(t, f, left.ID)
		f.call(t, "GET", "/data/schemas/"+f.right.ID+"/instances/"+target.ID, nil, 404, nil)
		read(t, f, right)
		replayMixedTransaction(t, f, deletion, deleted)
		f.set(t, "link.delete", f.edge.ID, deny)
		f.transaction(t, deletion, true, 403)
		narrow := allow
		narrow.ReadFields = []string{testFieldCode}
		f.set(t, "link.delete", f.edge.ID, allow)
		f.set(t, "instance.read", f.right.ID, narrow)
		f.transaction(t, deletion, true, 409)
		f.set(t, "instance.read", f.right.ID, allow)
		replayMixedTransaction(t, f, deletion, deleted)
		f.txCounts(t, 1, 1, 0, 4, 8, 7)
	})

	t.Run("RollbackAndFailureReceipts", func(t *testing.T) {
		f := newManagedTransactionFixture(t, driver, func(link *c.Link) { link.Cardinality = "1:1" })
		invalid := mixedTransactionBody(f)
		invalid.Links[0].Target.ClientKey = "left"
		failMixedTransaction(t, f, invalid, "invalid_transaction_endpoint")
		f.txCounts(t, 0, 0, 0, 0, 0, 1)

		missing := mixedTransactionBody(f)
		missing.Links[0].Source = c.TransactionEndpoint{ID: c.NewID()}
		failMixedTransaction(t, f, missing, "not_found")
		f.txCounts(t, 0, 0, 0, 0, 0, 2)
		hidden := allow
		hidden.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D2")}
		f.set(t, "instance.read", f.right.ID, hidden)
		restricted := mixedTransactionBody(f)
		failMixedTransaction(t, f, restricted, "not_found")
		f.set(t, "instance.read", f.right.ID, allow)
		// Restoring access cannot turn a saved failure into a new submission.
		if got := f.transaction(t, restricted, false, 200); !got.Replayed || got.Committed || got.Status != "failed" || got.Error == nil || got.Error.Code != "not_found" {
			t.Fatal("restored access changed a terminal failure receipt")
		}
		f.txCounts(t, 0, 0, 0, 0, 0, 3)

		// The last edge fails after three object writes and a valid first edge.
		conflict := mixedTransactionBody(f)
		conflict.Operations = append(conflict.Operations, transactionCreate(f.right.ID, "other", "C"))
		second := conflict.Links[0]
		second.ClientKey, second.Target.ClientKey = "second", "other"
		conflict.Links = append(conflict.Links, second)
		failMixedTransaction(t, f, conflict, "constraint_conflict")
		f.txCounts(t, 0, 0, 0, 0, 0, 4)
		conflict.Links = conflict.Links[:1]
		f.transaction(t, conflict, false, 409)
		conflict.IdempotencyKey = c.NewID()
		out := commitMixedTransaction(t, f, conflict)
		replayMixedTransaction(t, f, conflict, out)
		f.txCounts(t, 1, 2, 1, 3, 4, 5)
	})

	t.Run("LinkPropertyPermissions", func(t *testing.T) {
		field := c.NewID()
		f := newManagedRelationFixture(t, driver, func(link *c.Link) {
			link.Properties = []c.LinkProperty{{ID: field, Name: "用量", DataType: "decimal"}}
		})
		body := mixedTransactionBody(f)
		body.Links[0].Values = map[string]json.RawMessage{field: raw("9007199254740993.123456789012")}
		body.Links[0].LinkETag = digest(c.NewID())
		failMixedTransaction(t, f, body, "definition_changed")
		f.txCounts(t, 0, 0, 0, 0, 0, 1)

		body.IdempotencyKey, body.Links[0].LinkETag = c.NewID(), digest(f.edge)
		write := c.Decision{Allow: true, State: "initial", LinkPropertyScope: true, WriteFields: []string{field}}
		f.set(t, "link.create", f.edge.ID, write)
		f.set(t, "link.query", f.edge.ID, deny)
		out := commitMixedTransaction(t, f, body)
		replayMixedTransaction(t, f, body, out)
		f.set(t, "link.create", f.edge.ID, c.Decision{Allow: true, State: "initial", LinkPropertyScope: true})
		for _, lookup := range []bool{true, false} {
			f.transaction(t, body, lookup, 403)
		}
		f.set(t, "link.create", f.edge.ID, write)
		f.set(t, "link.query", f.edge.ID, allow)
		replayMixedTransaction(t, f, body, out)
		edge := out.LinkResults[0].Instance
		edge.Values = body.Links[0].Values
		facts(t, f, edge.SourceID, edge)
		f.txCounts(t, 1, 1, 1, 2, 3, 2)
	})
}
