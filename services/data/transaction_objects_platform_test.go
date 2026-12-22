package data

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedObjectTransactions(t *testing.T) {
	testManagedObjectTransactions(t, "mysql")
}

func TestPostgreSQLManagedObjectTransactions(t *testing.T) {
	testManagedObjectTransactions(t, "postgresql")
}

func objectTransactionPair(parent, child string) c.WriteTransactionRequest {
	detail := transactionCreate(child, "detail", "DETAIL")
	detail.ValueRefs = map[string]c.TransactionResultReference{testRefID: {ClientKey: "master"}}
	return c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{
		transactionCreate(parent, "master", "MASTER"), detail,
	}}
}

func checkObjectReceipt(t *testing.T, f *managedRelationFixture, body c.WriteTransactionRequest, first c.WriteTransactionResult) {
	t.Helper()
	first.Replayed = true
	for _, lookup := range []bool{true, false} {
		got := f.transaction(t, body, lookup, 200)
		if !reflect.DeepEqual(got, first) {
			t.Fatalf("object receipt changed on recovery (lookup=%t)", lookup)
		}
	}
}

func commitObjectTransaction(t *testing.T, f *managedRelationFixture, body c.WriteTransactionRequest, outcomes ...string) []c.WriteResult {
	t.Helper()
	got := f.transaction(t, body, false, 200)
	if !got.Atomic || !got.Committed || got.Status != "committed" || got.Replayed || got.Error != nil ||
		len(got.Results) != len(body.Operations) || len(got.Results) != len(outcomes) || len(got.LinkResults)+len(got.LinkDeleteResults) != 0 {
		t.Fatal("expected an atomic object transaction")
	}
	for i, item := range got.Results {
		op := body.Operations[i]
		if item.SchemaID != op.SchemaID || item.ClientKey != op.ClientKey || item.Outcome != outcomes[i] ||
			!uuidPattern.MatchString(item.ID) || op.ID != "" && item.ID != op.ID {
			t.Fatalf("incorrect object identity, order or outcome at position %d", i)
		}
		if item.Outcome == "deleted" {
			if item.ETag != "" || len(item.Values) != 0 {
				t.Fatal("delete receipt exposed object content")
			}
		} else if item.ETag == "" || strconv.Quote(item.ETag) == op.IfMatch {
			t.Fatal("missing or unchanged object ETag")
		}
	}
	checkObjectReceipt(t, f, body, got)
	return got.Results
}

func failObjectTransaction(t *testing.T, f *managedRelationFixture, body c.WriteTransactionRequest, code string) c.WriteTransactionResult {
	t.Helper()
	got := f.transaction(t, body, false, 200)
	if !got.Atomic || got.Committed || got.Replayed || got.Status != "failed" || got.Error == nil || got.Error.Code != code ||
		len(got.Results)+len(got.LinkResults)+len(got.LinkDeleteResults) != 0 {
		t.Fatalf("expected a terminal %s receipt without partial results", code)
	}
	checkObjectReceipt(t, f, body, got)
	return got
}

func checkTransactionObject(t *testing.T, f *managedRelationFixture, item c.WriteResult) {
	t.Helper()
	path := "/data/schemas/" + item.SchemaID + "/instances/" + item.ID
	if item.Outcome == "deleted" {
		f.request(t, "GET", path, nil, nil, 404, nil)
		return
	}
	var row c.Instance
	f.request(t, "GET", path, nil, nil, 200, &row)
	if row.ID != item.ID || row.SchemaID != item.SchemaID || row.ETag != item.ETag || !reflect.DeepEqual(row.Values, item.Values) {
		t.Fatal("stored object differs from its committed receipt")
	}
}

func testManagedObjectTransactions(t *testing.T, driver string) {
	t.Run("CreateReferencesAndReceipts", func(t *testing.T) {
		f := newManagedTransactionFixture(t, driver, nil)
		// Force the dependency to run against the normal Schema ID sort order.
		parent, child := f.left.ID, f.right.ID
		if parent < child {
			parent, child = child, parent
		}
		body := objectTransactionPair(parent, child)
		body.Operations[1].Values[testFieldPrice] = raw("900719925474099.123")
		missing := f.transaction(t, body, true, 200)
		if missing.Status != "not_found" || missing.Committed || missing.Replayed || missing.Error != nil || len(missing.Results) != 0 {
			t.Fatal("unexpected status for an unseen transaction")
		}
		f.txCounts(t, 0, 0, 0, 0, 0, 0)
		items := commitObjectTransaction(t, f, body, "created", "created")
		if !bytes.Equal(items[1].Values[testRefID], raw(items[0].ID)) ||
			!bytes.Equal(items[1].Values[testFieldPrice], body.Operations[1].Values[testFieldPrice]) {
			t.Fatal("result reference or decimal precision was lost")
		}
		for _, item := range items {
			checkTransactionObject(t, f, item)
		}
		// A literal UUID is a different intent even if it equals the resolved ID.
		body.Operations[1].ValueRefs = nil
		body.Operations[1].Values[testRefID] = raw(items[0].ID)
		f.transaction(t, body, true, 409)
		f.transaction(t, body, false, 409)
		f.txCounts(t, 1, 1, 0, 2, 2, 1)
	})

	t.Run("UpdateDeleteAndETags", func(t *testing.T) {
		f := newManagedTransactionFixture(t, driver, nil)
		seed := objectTransactionPair(f.left.ID, f.right.ID)
		seed.Operations[1].ValueRefs = nil
		created := commitObjectTransaction(t, f, seed, "created", "created")
		body := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{
			{SchemaID: f.left.ID, Operation: "upsert", ClientKey: "existing", IfMatch: strconv.Quote(created[0].ETag),
				Match:  &c.WriteMatch{IndexID: f.left.Schema.Indexes[0].ID, Values: map[string]json.RawMessage{testFieldCode: raw("MASTER")}},
				Values: map[string]json.RawMessage{testFieldDept: raw("D2")}},
			{SchemaID: f.right.ID, Operation: "update", ClientKey: "bind", ID: created[1].ID, IfMatch: strconv.Quote(created[1].ETag),
				ValueRefs: map[string]c.TransactionResultReference{testRefID: {ClientKey: "existing"}}},
		}}
		updated := commitObjectTransaction(t, f, body, "updated", "updated")
		if updated[0].ID != created[0].ID || !bytes.Equal(updated[0].Values[testFieldDept], raw("D2")) ||
			!bytes.Equal(updated[1].Values[testRefID], raw(created[0].ID)) {
			t.Fatal("unique-key upsert did not supply the existing object ID")
		}
		f.txCounts(t, 1, 1, 0, 4, 4, 2)

		change := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{
			{SchemaID: f.left.ID, Operation: "update", ClientKey: "edit", ID: updated[0].ID, IfMatch: strconv.Quote(updated[0].ETag),
				Values: map[string]json.RawMessage{testFieldDept: raw("D3")}},
			{SchemaID: f.right.ID, Operation: "delete", ClientKey: "remove", ID: updated[1].ID, IfMatch: strconv.Quote(created[1].ETag)},
		}}
		failObjectTransaction(t, f, change, "precondition_failed")
		f.txCounts(t, 1, 1, 0, 4, 4, 3)
		for _, item := range updated {
			checkTransactionObject(t, f, item)
		}
		change.IdempotencyKey = c.NewID()
		change.Operations[1].IfMatch = strconv.Quote(updated[1].ETag)
		final := commitObjectTransaction(t, f, change, "updated", "deleted")
		if !bytes.Equal(final[0].Values[testFieldDept], raw("D3")) {
			t.Fatal("mixed update and delete lost the update")
		}
		for _, item := range final {
			checkTransactionObject(t, f, item)
		}
		f.txCounts(t, 1, 0, 0, 6, 6, 4)
	})

	t.Run("UniqueConflictRollback", func(t *testing.T) {
		f := newManagedTransactionFixture(t, driver, nil)
		existing := c.NewID()
		f.add(t, f.right, existing, "DETAIL", "seed", nil)
		// The detail depends on the master, so the duplicate key always hits
		// after the other table, its history and its outbox have been written.
		body := objectTransactionPair(f.left.ID, f.right.ID)
		failObjectTransaction(t, f, body, "constraint_conflict")
		f.txCounts(t, 0, 1, 0, 0, 0, 1)
		var row c.Instance
		f.request(t, "GET", "/data/schemas/"+f.right.ID+"/instances/"+existing, nil, nil, 200, &row)
		if row.ID != existing || !bytes.Equal(row.Values[testFieldDept], raw("seed")) || !bytes.Equal(row.Values[testRefID], raw(nil)) {
			t.Fatal("conflicting transaction changed the preexisting object")
		}
		body.IdempotencyKey = c.NewID()
		body.Operations[1].Values[testFieldCode] = raw("RETRY")
		commitObjectTransaction(t, f, body, "created", "created")
		f.txCounts(t, 1, 2, 0, 2, 2, 2)
	})

	full := c.Decision{Allow: true, ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: "initial"}
	for _, code := range []string{"forbidden_field", "forbidden_row"} {
		t.Run("ReferenceWritePermissions/"+code, func(t *testing.T) {
			f := newManagedTransactionFixture(t, driver, nil)
			body := objectTransactionPair(f.left.ID, f.right.ID)
			parentID := c.NewID()
			body.Operations[0].Operation = "upsert"
			body.Operations[0].Match = &c.WriteMatch{ID: parentID}
			restricted := full
			if code == "forbidden_field" {
				restricted.WriteFields = []string{testFieldCode, testFieldDept}
			} else {
				restricted.NewRowFilter = &c.Expression{Op: "ne", Field: testRefID, Value: raw(parentID)}
			}
			f.set(t, "instance.create", f.right.ID, restricted)
			failed := failObjectTransaction(t, f, body, code)
			f.set(t, "instance.create", f.right.ID, full)
			checkObjectReceipt(t, f, body, failed)
			f.txCounts(t, 0, 0, 0, 0, 0, 1)
		})
	}

	t.Run("ReceiptAuthorization", func(t *testing.T) {
		f := newManagedTransactionFixture(t, driver, nil)
		body := objectTransactionPair(f.left.ID, f.right.ID)
		created := commitObjectTransaction(t, f, body, "created", "created")
		restricted := full
		restricted.ReadFields = []string{testFieldCode}
		f.set(t, "instance.create", f.right.ID, restricted)
		for _, lookup := range []bool{true, false} {
			got := f.transaction(t, body, lookup, 200)
			if !got.Committed || !got.Replayed || len(got.Results) != 2 || !reflect.DeepEqual(got.Results[0], created[0]) ||
				got.Results[1].ID != created[1].ID || len(got.Results[1].Values) != 1 || !bytes.Equal(got.Results[1].Values[testFieldCode], raw("DETAIL")) {
				t.Fatal("receipt ignored current per-model field access")
			}
		}
		edit := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{
			{SchemaID: f.right.ID, Operation: "update", ClientKey: "move", ID: created[1].ID, IfMatch: strconv.Quote(created[1].ETag),
				Values: map[string]json.RawMessage{testFieldDept: raw("D2")}},
		}}
		hidden := full
		hidden.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D2")}
		f.set(t, "instance.patch", f.right.ID, hidden)
		failObjectTransaction(t, f, edit, "not_found")
		f.txCounts(t, 1, 1, 0, 2, 2, 2)
		f.set(t, "instance.patch", f.right.ID, full)
		edit.IdempotencyKey = c.NewID()
		commitObjectTransaction(t, f, edit, "updated")
		// The receipt has D1 and the current row has D2. Neither alone
		// suffices to authorize disclosure of the original transaction.
		for _, dept := range []string{"D1", "D2"} {
			restricted.NewRowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(dept)}
			f.set(t, "instance.create", f.right.ID, restricted)
			f.transaction(t, body, true, 403)
			f.transaction(t, body, false, 403)
		}
		f.set(t, "instance.create", f.right.ID, full)
		restored := f.transaction(t, body, true, 200)
		if !restored.Replayed || !restored.Committed || !reflect.DeepEqual(restored.Results, created) {
			t.Fatal("authorization changes replaced the original receipt")
		}
		f.txCounts(t, 1, 1, 0, 3, 3, 3)
	})
}
