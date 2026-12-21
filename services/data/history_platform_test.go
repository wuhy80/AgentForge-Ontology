package data

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedHistoryReads(t *testing.T) {
	testManagedHistoryReads(t, "mysql")
}

func TestPostgreSQLManagedHistoryReads(t *testing.T) {
	testManagedHistoryReads(t, "postgresql")
}

func TestMySQLManagedHistoryRestore(t *testing.T) {
	testManagedHistoryRestore(t, "mysql")
}

func TestPostgreSQLManagedHistoryRestore(t *testing.T) {
	testManagedHistoryRestore(t, "postgresql")
}

func newManagedHistoryClients(t *testing.T, driver string, writes map[string]c.Decision) (*managedMutationTest, *managedMutationTest) {
	t.Helper()
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	createManagedReadTable(t, engine, d)

	// Both tenants have a ready gate for the same physical table. A foreign
	// revision must be rejected even after metadata and authorization succeed.
	other := d
	other.TenantID = c.NewID()
	const gate = `INSERT INTO af_data_gates
		(tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature)
		VALUES (?,?,?,'',?,'ready',?,?)`
	db, postgres := engine.DB(), driver == "postgresql"
	if _, err := db.ExecContext(t.Context(), managedSQL(gate, postgres), other.TenantID, other.ID,
		digest(other), c.NewID(), string(mustMutationJSON(t, other)), storageSignature(other)); err != nil {
		t.Fatal("create second tenant history gate")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_record_history", "af_data_outbox", "af_data_idempotency", "af_data_write_receipts"} {
			stmt := "DELETE FROM " + table + " WHERE tenant_id IN (?,?) AND schema_id=?"
			if _, err := db.ExecContext(ctx, managedSQL(stmt, postgres), d.TenantID, other.TenantID, d.ID); err != nil {
				t.Errorf("clean up history fixture in %s", table)
			}
		}
		const remove = "DELETE FROM af_data_gates WHERE tenant_id=? AND definition_id=?"
		if _, err := db.ExecContext(ctx, managedSQL(remove, postgres), other.TenantID, other.ID); err != nil {
			t.Error("clean up second tenant history gate")
		}
	})

	subject := c.NewID()
	clients := map[string]*managedMutationTest{}
	for _, model := range []c.Definition{d, other} {
		clients[model.TenantID] = &managedMutationTest{
			t: t, db: db, postgres: postgres, d: model,
			p:        c.Principal{TenantID: model.TenantID, Subject: subject},
			decision: c.Decision{Allow: true, State: c.NewID(), ReadFields: []string{"*"}},
		}
	}
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client := clients[r.Header.Get("X-Tenant-ID")]
		if client == nil || r.Method != "GET" || r.URL.Path != "/metadata/definitions/"+d.ID {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, c.CurrentDefinition{Definition: client.d, ETag: digest(client.d), Status: "active"})
	}))
	t.Cleanup(meta.Close)
	app := NewHandler(Config{Engine: engine, MetadataURL: meta.URL, ServiceToken: c.NewID(), CursorSecret: c.NewID(),
		Authorizer: authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			client := clients[p.TenantID]
			if client == nil || p.Subject != subject || req.ResourceID != d.ID {
				return c.Decision{}, nil
			}
			// Keep write access unchanged when narrowing instance.read.
			switch req.Operation {
			case "instance.read":
				return client.decision, nil
			case "instance.create", "instance.patch", "instance.delete", "instance.upsert":
				if decision, ok := writes[req.Operation]; ok && p.TenantID == d.TenantID {
					return decision, nil
				}
				return c.Decision{Allow: true, State: client.decision.State, ReadFields: []string{"*"}, WriteFields: []string{"*"}}, nil
			default:
				return c.Decision{}, nil
			}
		})})
	for _, client := range clients {
		client.app = app
	}
	return clients[d.TenantID], clients[other.TenantID]
}

func testManagedHistoryReads(t *testing.T, driver string) {
	f, other := newManagedHistoryClients(t, driver, nil)
	const code = "历史记录"
	row := f.create(code)
	path := "/" + row.ID
	history := path + "/history"
	patch := func(etag string, values map[string]json.RawMessage) string {
		t.Helper()
		next := f.instance(f.call("PATCH", path, c.WriteRequest{Values: values}, strconv.Quote(etag), 200))
		if next.ID != row.ID || next.ETag == etag {
			t.Fatal("invalid history anchor after update")
		}
		return next.ETag
	}
	changed := patch(row.ETag, map[string]json.RawMessage{testFieldDept: raw("D2"), testFieldPrice: raw("12.5")})
	current := patch(changed, map[string]json.RawMessage{testFieldPrice: raw("98.765")})
	// Upsert lets the second tenant use exactly the same entity ID.
	upsert := c.UpsertRequest{Match: c.WriteMatch{ID: row.ID}, Values: mutationValues("另一租户"), IdempotencyKey: c.NewID()}
	foreign := mutationDecode[c.WriteResult](t, other.call("POST", "/upsert", upsert, "", 201))
	if foreign.ID != row.ID || foreign.ETag == "" {
		t.Fatal("missing same-ID record in second tenant")
	}

	page := func(client *managedMutationTest, query, etag string, size int, more bool) c.RecordHistoryPage {
		t.Helper()
		out := mutationDecode[c.RecordHistoryPage](t, client.call("GET", history+query, nil, "", 200))
		if out.Deleted != (etag == "") || out.CurrentETag != etag || len(out.Data) != size ||
			out.HasMore != more || (out.NextCursor != "") != more {
			t.Fatal("unexpected history page, continuation or current record state")
		}
		for _, entry := range out.Data {
			_, err := time.Parse(time.RFC3339Nano, entry.CreatedAt)
			if err != nil || !uuidPattern.MatchString(entry.ID) || entry.ActorID != client.p.Subject || entry.RestoredFrom != "" {
				t.Fatal("invalid revision metadata")
			}
		}
		return out
	}
	detail := func(entry c.RecordHistoryEntry, etag string) c.RecordHistoryDetail {
		t.Helper()
		out := mutationDecode[c.RecordHistoryDetail](t, f.call("GET", history+"/"+entry.ID, nil, "", 200))
		if !reflect.DeepEqual(out.Entry, entry) || out.Deleted != (etag == "") || out.CurrentETag != etag {
			t.Fatal("revision detail disagrees with history list or current record state")
		}
		return out
	}
	reject := func(client *managedMutationTest, suffix string, status int, code string) {
		t.Helper()
		failure := mutationDecode[c.Error](t, client.call("GET", history+suffix, nil, "", status))
		if failure.Code != code {
			t.Fatalf("history rejection got %s, want %s", failure.Code, code)
		}
	}

	first := page(f, "?limit=2", current, 2, true)
	continuation := "?limit=2&cursor=" + url.QueryEscape(first.NextCursor)
	last := page(f, continuation, current, 1, false)
	price, move, create := first.Data[0], first.Data[1], last.Data[0]
	allFields := []string{testFieldCode, testFieldPrice, testFieldDept}
	if price.Operation != c.RecordHistoryUpdate || !slices.Equal(price.ChangedFieldIDs, []string{testFieldPrice}) ||
		move.Operation != c.RecordHistoryUpdate || !slices.Equal(move.ChangedFieldIDs, []string{testFieldPrice, testFieldDept}) ||
		create.Operation != c.RecordHistoryCreate || !slices.Equal(create.ChangedFieldIDs, allFields) {
		t.Fatal("history pagination lost revision order or changed fields")
	}
	revision := detail(move, current)
	wantChanges := []c.RecordHistoryFieldChange{
		{FieldID: testFieldPrice, Before: raw(nil), After: raw("12.500")},
		{FieldID: testFieldDept, Before: raw("D1"), After: raw("D2")},
	}
	wantPreview := []c.RecordHistoryFieldChange{
		{FieldID: testFieldPrice, Before: raw("98.765"), After: raw("12.500"), Restorable: true},
	}
	if !reflect.DeepEqual(revision.Changes, wantChanges) || !reflect.DeepEqual(revision.RestoreChanges, wantPreview) {
		t.Fatal("history lost explicit null, canonical decimal or current-to-revision preview")
	}

	foreignPage := page(other, "", foreign.ETag, 1, false)
	reject(other, "/"+move.ID, 404, "history_not_found")
	reject(f, "/"+foreignPage.Data[0].ID, 404, "history_not_found")
	reject(other, continuation, 422, "invalid_cursor")

	// The price-only update disappears, including on direct revision lookup.
	full := f.decision
	f.decision.ReadFields, f.decision.State = []string{testFieldDept}, c.NewID()
	reject(f, continuation, 422, "invalid_cursor")
	visible := page(f, "", current, 2, false)
	if visible.Data[0].ID != move.ID || visible.Data[1].ID != create.ID ||
		!slices.Equal(visible.Data[0].ChangedFieldIDs, []string{testFieldDept}) ||
		!slices.Equal(visible.Data[1].ChangedFieldIDs, []string{testFieldDept}) {
		t.Fatal("history list exposed a hidden column or revision")
	}
	reject(f, "/"+price.ID, 404, "history_not_found")
	projected := detail(visible.Data[1], current)
	if len(projected.Fields) != 1 || projected.Fields[0].ID != testFieldDept ||
		!reflect.DeepEqual(projected.Changes, []c.RecordHistoryFieldChange{{FieldID: testFieldDept, After: raw("D1")}}) ||
		!reflect.DeepEqual(projected.RestoreChanges, []c.RecordHistoryFieldChange{{FieldID: testFieldDept, Before: raw("D2"), After: raw("D1"), Restorable: true}}) {
		t.Fatal("creation detail or preview did not respect current column access")
	}

	// The current row and both sides of a revision must pass the row filter.
	onlyDept := func(dept string) {
		f.decision = full
		f.decision.State = c.NewID()
		f.decision.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(dept)}
	}
	onlyDept("D2")
	if page(f, "", current, 1, false).Data[0].ID != price.ID {
		t.Fatal("row filtering did not retain just the in-scope update")
	}
	reject(f, "/"+move.ID, 404, "history_not_found")
	onlyDept("D1")
	reject(f, "", 404, "history_not_found")
	reject(f, "/"+create.ID, 404, "history_not_found")

	f.decision = full
	f.call("DELETE", path, nil, strconv.Quote(current), 204)
	reject(f, continuation, 422, "invalid_cursor")
	deleted := page(f, "", "", 4, false)
	remove := deleted.Data[0]
	if remove.Operation != c.RecordHistoryDelete || !slices.Equal(remove.ChangedFieldIDs, allFields) ||
		!reflect.DeepEqual(deleted.Data[1:], []c.RecordHistoryEntry{price, move, create}) {
		t.Fatal("deletion did not preserve earlier revisions")
	}
	tombstone := detail(remove, "")
	if len(tombstone.Changes) != len(allFields) || len(tombstone.RestoreChanges) != len(allFields) {
		t.Fatal("incomplete deletion detail")
	}
	for i, value := range []string{code, "98.765", "D2"} {
		change := c.RecordHistoryFieldChange{FieldID: allFields[i], Before: raw(value)}
		preview := c.RecordHistoryFieldChange{FieldID: allFields[i], After: raw(value), Restorable: true}
		if !reflect.DeepEqual(tombstone.Changes[i], change) || !reflect.DeepEqual(tombstone.RestoreChanges[i], preview) {
			t.Fatal("delete detail must use the final pre-delete snapshot")
		}
	}
	detail(create, "")
	onlyDept("D2")
	if !reflect.DeepEqual(page(f, "", "", 2, false).Data, []c.RecordHistoryEntry{remove, price}) {
		t.Fatal("deleted record history did not apply current row access to every snapshot")
	}
	onlyDept("D1")
	reject(f, "", 404, "history_not_found")
	reject(f, "/"+create.ID, 404, "history_not_found")
	page(other, "", foreign.ETag, 1, false)
}

func testManagedHistoryRestore(t *testing.T, driver string) {
	writes := map[string]c.Decision{}
	f, _ := newManagedHistoryClients(t, driver, writes)
	const code = "历史恢复"
	row := f.create(code)
	path := "/" + row.ID
	history := path + "/history"
	latest := func(size int, etag, operation string) c.RecordHistoryEntry {
		t.Helper()
		page := mutationDecode[c.RecordHistoryPage](t, f.call("GET", history, nil, "", 200))
		if len(page.Data) != size || page.HasMore || page.Deleted != (etag == "") || page.CurrentETag != etag ||
			page.Data[0].Operation != operation || !uuidPattern.MatchString(page.Data[0].ID) {
			t.Fatalf("unexpected history after %s", operation)
		}
		return page.Data[0]
	}
	// historyRequest supports both If-Match and If-None-Match. Use the same
	// principal and handler as the managed writes, without opening another store.
	client := &mutationFixture{p: f.p, current: c.CurrentDefinition{Definition: f.d}, handler: f.app}
	restore := func(source string, req c.RecordHistoryRestoreRequest, headers map[string]string, status int, wantCode string) c.RecordHistoryRestoreResult {
		t.Helper()
		w := historyRequest(t, client, "POST", "/instances"+history+"/"+source+"/restore", req, headers, status)
		if status != 200 {
			if failure := mutationDecode[c.Error](t, w); failure.Code != wantCode {
				t.Fatalf("restore rejection got %s, want %s", failure.Code, wantCode)
			}
			return c.RecordHistoryRestoreResult{}
		}
		result := mutationDecode[c.RecordHistoryRestoreResult](t, w)
		got := result.Instance
		if got.ID != row.ID || got.SchemaID != row.SchemaID || got.ETag == "" || w.Header().Get("ETag") != strconv.Quote(got.ETag) ||
			result.RestoredRevisionID != source || result.Recreated != (headers["If-None-Match"] == "*") {
			t.Fatal("incorrect restore identity, source, mode or strong ETag")
		}
		return result
	}
	restoreAndReplay := func(source string, req c.RecordHistoryRestoreRequest, headers map[string]string, previousETag string) c.Instance {
		t.Helper()
		first := restore(source, req, headers, 200, "")
		if first.Replayed || first.Instance.ETag == previousETag {
			t.Fatal("first restore did not issue a new ETag")
		}
		replay := restore(source, req, headers, 200, "")
		first.Replayed = true
		if !reflect.DeepEqual(replay, first) || !reflect.DeepEqual(f.instance(f.call("GET", path, nil, "", 200)), first.Instance) {
			t.Fatal("restore replay and persisted record disagree with the original result")
		}
		return first.Instance
	}
	checkEvidence := func(size int, etag, source string, changes []c.RecordHistoryFieldChange) {
		t.Helper()
		entry := latest(size, etag, c.RecordHistoryRestore)
		fields := make([]string, len(changes))
		for i, change := range changes {
			fields[i] = change.FieldID
		}
		if entry.ID == source || entry.RestoredFrom != source || entry.ActorID != f.p.Subject || !slices.Equal(entry.ChangedFieldIDs, fields) {
			t.Fatal("restore did not create distinct evidence linked to the source revision")
		}
		detail := mutationDecode[c.RecordHistoryDetail](t, f.call("GET", history+"/"+entry.ID, nil, "", 200))
		if !reflect.DeepEqual(detail.Entry, entry) || !reflect.DeepEqual(detail.Changes, changes) ||
			detail.CurrentETag != etag || detail.Deleted || len(detail.RestoreChanges) != 0 {
			t.Fatal("restore evidence does not describe the committed change")
		}
	}

	created := latest(1, row.ETag, c.RecordHistoryCreate).ID
	patch := c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw("D2"), testFieldPrice: raw("12.5")}}
	updated := f.instance(f.call("PATCH", path, patch, strconv.Quote(row.ETag), 200))
	req := c.RecordHistoryRestoreRequest{FieldIDs: []string{testFieldDept}, IdempotencyKey: c.NewID()}
	match := map[string]string{"If-Match": strconv.Quote(updated.ETag)}
	restore(created, req, nil, 428, "precondition_required")
	restore(created, req, map[string]string{"If-Match": "W/" + match["If-Match"]}, 428, "precondition_required")
	restore(created, req, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 412, "precondition_failed")

	// The current department is visible, but the source revision is outside it.
	full := f.decision
	deptD2 := &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D2")}
	f.decision.RowFilter, f.decision.State = deptD2, c.NewID()
	restore(created, req, match, 404, "history_not_found")
	f.decision = full
	writes["instance.patch"] = c.Decision{Allow: true, State: c.NewID(), ReadFields: []string{"*"}, WriteFields: []string{testFieldPrice}}
	restore(created, req, match, 403, "forbidden_field")
	writes["instance.patch"] = c.Decision{Allow: true, State: c.NewID(), ReadFields: []string{"*"}, WriteFields: []string{"*"}, NewRowFilter: deptD2}
	restore(created, req, match, 403, "forbidden_row")
	delete(writes, "instance.patch")
	f.effects(1, 2, 1, 0)

	restored := restoreAndReplay(created, req, match, updated.ETag)
	expected := mutationValues(code)
	expected[testFieldPrice] = raw("12.500")
	if !reflect.DeepEqual(restored.Values, expected) {
		t.Fatal("partial restore changed the unselected price or missed the department")
	}
	changed := req
	changed.FieldIDs = []string{testFieldPrice}
	restore(created, changed, match, 409, "idempotency_conflict")
	restore(created, req, map[string]string{"If-Match": strconv.Quote(restored.ETag)}, 409, "idempotency_conflict")
	f.decision.ReadFields, f.decision.State = []string{testFieldDept}, c.NewID()
	projected := restore(created, req, match, 200, "")
	if !projected.Replayed || projected.Instance.ETag != restored.ETag ||
		!reflect.DeepEqual(projected.Instance.Values, map[string]json.RawMessage{testFieldDept: raw("D1")}) {
		t.Fatal("restore receipt ignored current read projection")
	}
	f.decision.ReadFields, f.decision.State = []string{testFieldPrice}, c.NewID()
	restore(created, req, match, 403, "forbidden_field")
	f.decision = full
	checkEvidence(3, restored.ETag, created, []c.RecordHistoryFieldChange{
		{FieldID: testFieldDept, Before: raw("D2"), After: raw("D1")},
	})
	f.effects(1, 3, 1, 1)

	f.call("DELETE", path, nil, strconv.Quote(restored.ETag), 204)
	deleted := latest(4, "", c.RecordHistoryDelete).ID
	recreate := c.RecordHistoryRestoreRequest{FieldIDs: []string{testFieldCode, testFieldPrice, testFieldDept}, IdempotencyKey: c.NewID()}
	absent := map[string]string{"If-None-Match": "*"}
	restore(deleted, recreate, map[string]string{"If-Match": strconv.Quote(restored.ETag)}, 412, "precondition_failed")
	writes["instance.create"] = c.Decision{}
	restore(deleted, recreate, absent, 403, "forbidden")
	delete(writes, "instance.create")
	f.effects(0, 4, 1, 1)

	rebuilt := restoreAndReplay(deleted, recreate, absent, restored.ETag)
	if !reflect.DeepEqual(rebuilt.Values, restored.Values) {
		t.Fatal("recreation did not use the final pre-delete snapshot")
	}
	writes["instance.create"] = c.Decision{}
	restore(deleted, recreate, absent, 403, "forbidden")
	delete(writes, "instance.create")
	recreate.IdempotencyKey = c.NewID()
	restore(deleted, recreate, absent, 412, "precondition_failed")
	checkEvidence(5, rebuilt.ETag, deleted, []c.RecordHistoryFieldChange{
		{FieldID: testFieldCode, After: raw(code)},
		{FieldID: testFieldPrice, After: raw("12.500")},
		{FieldID: testFieldDept, After: raw("D1")},
	})
	f.effects(1, 5, 1, 2)
}
