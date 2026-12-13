package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

type capturedRevision struct {
	id, operation, actor, schemaDigest string
	ordinal                            uint64
	before, after                      sql.NullString
	restoredFrom                       sql.NullString
}

func readCapturedRevisions(t *testing.T, db *sql.DB, tenant, schema, record string) []capturedRevision {
	t.Helper()
	rows, err := db.Query(`SELECT id,ordinal,operation,actor_id,schema_digest,before_json,after_json,restored_from
FROM af_data_record_history WHERE tenant_id=? AND schema_id=? AND entity_id=? ORDER BY ordinal`, tenant, schema, record)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var entries []capturedRevision
	for rows.Next() {
		var item capturedRevision
		if err := rows.Scan(&item.id, &item.ordinal, &item.operation, &item.actor, &item.schemaDigest, &item.before, &item.after, &item.restoredFrom); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, item)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return entries
}

func capturedSnapshot(t *testing.T, raw sql.NullString) c.Instance {
	t.Helper()
	var row c.Instance
	if !raw.Valid || json.Unmarshal([]byte(raw.String), &row) != nil {
		t.Fatal("invalid journal snapshot")
	}
	return row
}

func TestMySQLRecordHistoryCapturesCanonicalValuesAndDeletion(t *testing.T) {
	calculated := c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: calculated, Name: "双倍价格", DataType: "decimal", Precision: 20, Scale: 3, Nullable: true, ReadOnly: true,
			Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add", Args: []c.CalculationField{{FieldID: testFieldPrice}, {FieldID: testFieldPrice}}}}})
	})
	row := f.create("HISTORY")
	entries := readCapturedRevisions(t, f.engine.DB(), f.p.TenantID, row.SchemaID, row.ID)
	if len(entries) != 1 || entries[0].ordinal != 1 || entries[0].operation != c.RecordHistoryCreate || entries[0].before.Valid || entries[0].actor != f.p.Subject || entries[0].schemaDigest != f.current.ETag {
		t.Fatalf("incorrect creation evidence: %+v", entries)
	}
	created := capturedSnapshot(t, entries[0].after)
	if _, found := created.Values[calculated]; found || created.ID != row.ID || created.ETag != row.ETag {
		t.Fatal("creation journal contains calculated values or lost identity")
	}
	changed := mutationDecode[c.Instance](t, f.call("PATCH", "/instances/"+row.ID, c.WriteRequest{Values: map[string]json.RawMessage{testFieldPrice: raw("1.2")}}, row.ETag, 200))
	entries = readCapturedRevisions(t, f.engine.DB(), f.p.TenantID, row.SchemaID, row.ID)
	if len(entries) != 2 || entries[1].ordinal != 2 || entries[1].operation != c.RecordHistoryUpdate {
		t.Fatalf("incorrect update evidence: %+v", entries)
	}
	before, after := capturedSnapshot(t, entries[1].before), capturedSnapshot(t, entries[1].after)
	if string(before.Values[testFieldPrice]) != "null" || string(after.Values[testFieldPrice]) != `"1.200"` || after.ETag != changed.ETag {
		t.Fatalf("journal did not capture MySQL canonical values: %s -> %s", before.Values[testFieldPrice], after.Values[testFieldPrice])
	}
	f.call("DELETE", "/instances/"+row.ID, nil, changed.ETag, 204)
	entries = readCapturedRevisions(t, f.engine.DB(), f.p.TenantID, row.SchemaID, row.ID)
	if len(entries) != 3 || entries[2].ordinal != 3 || entries[2].operation != c.RecordHistoryDelete || entries[2].after.Valid || string(capturedSnapshot(t, entries[2].before).Values[testFieldPrice]) != `"1.200"` {
		t.Fatal("deletion lost its private tombstone snapshot")
	}
}

func TestMySQLRecordHistoryFailureRollsBackDataAndReceipt(t *testing.T) {
	f := newMutationFixture(t)
	row := f.create("HISTORY-ROLLBACK")
	before := f.counts()
	trigger := physical("history_fail_", c.NewID())
	statement := "CREATE TRIGGER " + quote(trigger) + " BEFORE INSERT ON af_data_record_history FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected history failure'; END IF; END"
	if _, err := f.engine.DB().Exec(statement); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	f.call("PATCH", "/instances/"+row.ID, c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw("D2")}}, row.ETag, 500)
	current := mutationDecode[c.Instance](t, f.call("GET", "/instances/"+row.ID, nil, "", 200))
	if current.ETag != row.ETag || string(current.Values[testFieldDept]) != `"D1"` || f.counts() != before {
		t.Fatal("failed history write left mutated row, outbox or receipt")
	}
	entries := readCapturedRevisions(t, f.engine.DB(), f.p.TenantID, row.SchemaID, row.ID)
	if len(entries) != 1 {
		t.Fatal("failed history write committed evidence")
	}
	key := c.NewID()
	f.call("POST", "/instances", c.WriteRequest{Values: mutationValues("FAILED-CREATE"), IdempotencyKey: key}, "", 500)
	var receipts int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_idempotency WHERE tenant_id=? AND request_key=?", f.p.TenantID, key).Scan(&receipts); err != nil || receipts != 0 || f.counts() != before {
		t.Fatal("failed history create committed data or an idempotency receipt")
	}
}

func TestMySQLRecordHistoryTransactionBulkAndReplay(t *testing.T) {
	f := newTransactionFixture(t)
	body := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{
		transactionCreate(f.current.Definition.ID, "first", "TX-FIRST"), transactionCreate(f.second.Definition.ID, "second", "TX-SECOND"),
	}}
	first := f.transaction(body, false, 200)
	if !first.Committed {
		t.Fatal("transaction seed failed")
	}
	f.transaction(body, false, 200)
	f.transaction(body, true, 200)
	for _, row := range first.Results {
		entries := readCapturedRevisions(t, f.engine.DB(), f.p.TenantID, row.SchemaID, row.ID)
		if len(entries) != 1 || entries[0].operation != c.RecordHistoryCreate {
			t.Fatal("transaction replay duplicated creation history")
		}
	}
	other := f.create("BULK-SECOND")
	bulk := c.BulkWriteRequest{IdempotencyKey: c.NewID(), Items: []c.BulkWriteItem{
		{ClientKey: "first", ID: first.Results[0].ID, IfMatch: `"` + first.Results[0].ETag + `"`, Values: map[string]json.RawMessage{testFieldDept: raw("D2")}},
		{ClientKey: "second", ID: other.ID, IfMatch: `"` + other.ETag + `"`, Values: map[string]json.RawMessage{testFieldDept: raw("D2")}},
	}}
	updated := mutationDecode[c.BulkWriteResult](t, f.call("POST", "/instances/bulk-update", bulk, "", 200))
	f.call("POST", "/instances/bulk-update", bulk, "", 200)
	for _, row := range updated.Results {
		if entries := readCapturedRevisions(t, f.engine.DB(), f.p.TenantID, row.SchemaID, row.ID); len(entries) != 2 {
			t.Fatal("bulk replay duplicated update history")
		}
	}
	// Both updates share a unique price constraint; failure after the first
	// item must roll back the first item's journal as well as its data.
	conflict := c.BulkWriteRequest{IdempotencyKey: c.NewID()}
	for i, row := range updated.Results {
		conflict.Items = append(conflict.Items, c.BulkWriteItem{ClientKey: fmt.Sprint(i), ID: row.ID, IfMatch: `"` + row.ETag + `"`, Values: map[string]json.RawMessage{testFieldPrice: raw("1.000")}})
	}
	before := f.counts()
	f.call("POST", "/instances/bulk-update", conflict, "", 409)
	if f.counts() != before {
		t.Fatal("failed bulk retained data event or receipt")
	}
	for _, row := range updated.Results {
		if entries := readCapturedRevisions(t, f.engine.DB(), f.p.TenantID, row.SchemaID, row.ID); len(entries) != 2 {
			t.Fatal("failed bulk retained partial history")
		}
	}
}

func TestMySQLRecordHistoryFilesAndRestoreMarker(t *testing.T) {
	fieldID := c.NewID()
	f := newMutationFixture(t, func(d *c.Definition) {
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: fieldID, Name: "附件", DataType: "longtext", Nullable: true, FileKind: c.FilePropertyAttachmentList})
	})
	row := f.create("FILE-HISTORY")
	fileBody := []byte("file-content-never-retained-in-record-history")
	path := "/data/schemas/" + row.SchemaID + "/instances/" + row.ID + "/files/" + fieldID
	r := httptest.NewRequest("PUT", path+"?name=sample.txt", bytes.NewReader(fileBody))
	r.Header.Set("If-Match", `"`+row.ETag+`"`)
	r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatalf("file upload: %d %s", w.Code, w.Body)
	}
	entries := readCapturedRevisions(t, f.engine.DB(), f.p.TenantID, row.SchemaID, row.ID)
	if len(entries) != 2 || strings.Contains(entries[1].after.String, string(fileBody)) || !strings.Contains(entries[1].after.String, "sample.txt") {
		t.Fatal("file history lost its summary or retained a file body")
	}
	ctx := withHistoryRestore(context.Background(), entries[0].id)
	if err := f.core.withMutationStore(ctx, f.p, f.current, func(store mutationStore) error {
		old, _, err := store.Lookup(ctx, mutationMatch{ID: row.ID})
		if err != nil {
			return err
		}
		next := old
		next.ETag, next.Values = c.NewID(), projectInstance(old, []string{"*"}).Values
		next.Values[testFieldDept] = raw("RESTORED")
		return store.Update(ctx, old, next, []string{testFieldDept})
	}); err != nil {
		t.Fatal(err)
	}
	entries = readCapturedRevisions(t, f.engine.DB(), f.p.TenantID, row.SchemaID, row.ID)
	if len(entries) != 3 || entries[2].operation != c.RecordHistoryRestore || entries[2].restoredFrom.String != entries[0].id {
		t.Fatal("restore update lost source revision identity")
	}
	// A recreation is another restore event, keeping the record-local ordinal.
	current := capturedSnapshot(t, entries[2].after)
	if err := f.core.withMutationStore(context.Background(), f.p, f.current, func(store mutationStore) error { return store.Delete(context.Background(), current) }); err != nil {
		t.Fatal(err)
	}
	current.ETag = c.NewID()
	current.Values[fieldID] = json.RawMessage("null")
	if err := f.core.withMutationStore(ctx, f.p, f.current, func(store mutationStore) error { return store.Insert(ctx, current) }); err != nil {
		t.Fatal(err)
	}
	entries = readCapturedRevisions(t, f.engine.DB(), f.p.TenantID, row.SchemaID, row.ID)
	if len(entries) != 5 || entries[4].ordinal != 5 || entries[4].operation != c.RecordHistoryRestore || entries[4].before.Valid || !entries[4].after.Valid {
		t.Fatal("restore recreation lost tombstone or ordinal")
	}
}

func TestMySQLRecordHistoryOrdinalsSerializeWithinRecord(t *testing.T) {
	f := newMutationFixture(t)
	row := f.create("HISTORY-CONCURRENT")
	errors := make(chan error, 4)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx := context.Background()
			errors <- f.core.withMutationStore(ctx, f.p, f.current, func(store mutationStore) error {
				old, _, err := store.Lookup(ctx, mutationMatch{ID: row.ID})
				if err != nil {
					return err
				}
				next := old
				next.ETag, next.Values = c.NewID(), projectInstance(old, []string{"*"}).Values
				next.Values[testFieldDept] = raw(fmt.Sprint(i))
				return store.Update(ctx, old, next, []string{testFieldDept})
			})
		}(i)
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	entries := readCapturedRevisions(t, f.engine.DB(), f.p.TenantID, row.SchemaID, row.ID)
	if len(entries) != 5 {
		t.Fatal("concurrent writes lost history")
	}
	for i, entry := range entries {
		if entry.ordinal != uint64(i+1) {
			t.Fatal("record-local history has a gap or duplicate")
		}
		if i > 0 && capturedSnapshot(t, entries[i-1].after).ETag != capturedSnapshot(t, entry.before).ETag {
			t.Fatal("concurrent history snapshots are not contiguous")
		}
	}
}
