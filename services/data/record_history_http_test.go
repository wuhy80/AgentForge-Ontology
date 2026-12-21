package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func historyRequest(t *testing.T, f *mutationFixture, method, suffix string, body any, headers map[string]string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "/data/schemas/"+f.current.Definition.ID+suffix, bytes.NewReader(mustMutationJSON(t, body)))
	r = r.WithContext(platform.WithPrincipal(context.Background(), f.p))
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s got %d want %d: %s", method, suffix, w.Code, status, w.Body)
	}
	return w
}

func TestMySQLRecordHistoryRestoreAndDeletedRecreation(t *testing.T) {
	f := newMutationFixture(t)
	row := f.create("HISTORY")
	path := "/instances/" + row.ID
	list := func() c.RecordHistoryPage {
		return mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history", nil, nil, 200))
	}
	initial := list()
	if len(initial.Data) != 1 || initial.Data[0].Operation != c.RecordHistoryCreate || initial.CurrentETag != row.ETag || initial.Deleted {
		t.Fatalf("invalid first history: %+v", initial)
	}
	created := initial.Data[0].ID
	updated := mutationDecode[c.Instance](t, f.call("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{testFieldPrice: raw("1234.001")}}, row.ETag, 200))
	first := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history?limit=1", nil, nil, 200))
	if len(first.Data) != 1 || !first.HasMore || !slices.Equal(first.Data[0].ChangedFieldIDs, []string{testFieldPrice}) {
		t.Fatalf("wrong changed fields: %+v", first)
	}
	second := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history?limit=1&cursor="+first.NextCursor, nil, nil, 200))
	if len(second.Data) != 1 || second.HasMore || second.Data[0].ID != created {
		t.Fatal("history pagination lost creation")
	}
	detail := mutationDecode[c.RecordHistoryDetail](t, historyRequest(t, f, "GET", path+"/history/"+created, nil, nil, 200))
	change := slices.IndexFunc(detail.RestoreChanges, func(x c.RecordHistoryFieldChange) bool { return x.FieldID == testFieldPrice })
	if change < 0 || string(detail.RestoreChanges[change].Before) != `"1234.001"` || string(detail.RestoreChanges[change].After) != "null" || !detail.RestoreChanges[change].Restorable {
		t.Fatalf("wrong restore preview: %+v", detail.RestoreChanges)
	}
	req := c.RecordHistoryRestoreRequest{FieldIDs: []string{testFieldPrice}, IdempotencyKey: c.NewID()}
	headers := map[string]string{"If-Match": strconv.Quote(updated.ETag)}
	restorePath := path + "/history/" + created + "/restore"
	restored := mutationDecode[c.RecordHistoryRestoreResult](t, historyRequest(t, f, "POST", restorePath, req, headers, 200))
	if string(restored.Instance.Values[testFieldPrice]) != "null" || restored.Instance.ETag == updated.ETag || restored.Recreated || restored.Replayed {
		t.Fatalf("invalid restore: %+v", restored)
	}
	replay := mutationDecode[c.RecordHistoryRestoreResult](t, historyRequest(t, f, "POST", restorePath, req, headers, 200))
	if !replay.Replayed || replay.Instance.ETag != restored.Instance.ETag || len(list().Data) != 3 {
		t.Fatal("restore replay duplicated a revision")
	}
	changed := req
	changed.FieldIDs = []string{testFieldDept}
	historyRequest(t, f, "POST", restorePath, changed, headers, 409)
	stale := req
	stale.IdempotencyKey = c.NewID()
	historyRequest(t, f, "POST", restorePath, stale, headers, 412)
	audit := list().Data[0]
	if audit.Operation != c.RecordHistoryRestore || audit.RestoredFrom != created || audit.ActorID != f.p.Subject {
		t.Fatalf("missing restore audit: %+v", audit)
	}
	historyRequest(t, f, "GET", path+"/history?limit=1&cursor="+first.NextCursor, nil, nil, 422)
	f.call("DELETE", path, nil, restored.Instance.ETag, 204)
	deleted := list()
	if !deleted.Deleted || deleted.CurrentETag != "" || deleted.Data[0].Operation != c.RecordHistoryDelete {
		t.Fatalf("missing deletion: %+v", deleted)
	}
	recreate := c.RecordHistoryRestoreRequest{FieldIDs: []string{testFieldCode, testFieldDept, testFieldPrice}, IdempotencyKey: c.NewID()}
	recreatePath := path + "/history/" + deleted.Data[0].ID + "/restore"
	creationHeaders := map[string]string{"If-None-Match": "*"}
	result := mutationDecode[c.RecordHistoryRestoreResult](t, historyRequest(t, f, "POST", recreatePath, recreate, creationHeaders, 200))
	if !result.Recreated || result.Instance.ID != row.ID || string(result.Instance.Values[testFieldCode]) != `"HISTORY"` {
		t.Fatalf("deleted record not recreated: %+v", result)
	}
	again := mutationDecode[c.RecordHistoryRestoreResult](t, historyRequest(t, f, "POST", recreatePath, recreate, creationHeaders, 200))
	if !again.Replayed || again.Instance.ETag != result.Instance.ETag {
		t.Fatal("deleted recreation replay failed")
	}
	recreate.IdempotencyKey = c.NewID()
	historyRequest(t, f, "POST", recreatePath, recreate, creationHeaders, 412)
}

func TestMySQLRecordHistoryRowAndColumnAuthorization(t *testing.T) {
	f := newMutationFixture(t)
	row := f.create("HISTORY-POLICY")
	path := "/instances/" + row.ID
	first := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history", nil, nil, 200)).Data[0].ID
	updated := mutationDecode[c.Instance](t, f.call("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw("D2"), testFieldPrice: raw("9.001")}}, row.ETag, 200))
	page := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history", nil, nil, 200))
	last := page.Data[0].ID
	read := c.Decision{Allow: true, State: "history-read", ReadFields: []string{testFieldCode, testFieldDept}, RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D2")}}
	f.policy["instance.read"] = read
	filtered := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history", nil, nil, 200))
	if len(filtered.Data) != 0 {
		t.Fatal("historical row outside current policy was disclosed")
	}
	historyRequest(t, f, "GET", path+"/history/"+last, nil, nil, 404)
	read.RowFilter = nil
	f.policy["instance.read"] = read
	detail := mutationDecode[c.RecordHistoryDetail](t, historyRequest(t, f, "GET", path+"/history/"+last, nil, nil, 200))
	if slices.ContainsFunc(detail.Changes, func(x c.RecordHistoryFieldChange) bool { return x.FieldID == testFieldPrice }) || slices.ContainsFunc(detail.Fields, func(x c.Property) bool { return x.ID == testFieldPrice }) {
		t.Fatal("hidden field leaked through detail")
	}
	req := c.RecordHistoryRestoreRequest{FieldIDs: []string{testFieldPrice}, IdempotencyKey: c.NewID()}
	historyRequest(t, f, "POST", path+"/history/"+first+"/restore", req, map[string]string{"If-Match": strconv.Quote(updated.ETag)}, 403)
	read.ReadFields = []string{"*"}
	read.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}
	f.policy["instance.read"] = read
	historyRequest(t, f, "GET", path+"/history", nil, nil, 404)
	read.RowFilter = nil
	f.policy["instance.read"] = read
	f.policy["instance.patch"] = c.Decision{Allow: true, State: "limited-writer", ReadFields: []string{"*"}, WriteFields: []string{testFieldPrice}}
	req.FieldIDs = []string{testFieldDept}
	historyRequest(t, f, "POST", path+"/history/"+first+"/restore", req, map[string]string{"If-Match": strconv.Quote(updated.ETag)}, 403)
	f.current.Definition.Schema.Properties[1].Deprecated = true
	detail = mutationDecode[c.RecordHistoryDetail](t, historyRequest(t, f, "GET", path+"/history/"+first, nil, nil, 200))
	if slices.ContainsFunc(detail.Changes, func(x c.RecordHistoryFieldChange) bool { return x.FieldID == testFieldPrice }) {
		t.Fatal("retired historic field disclosed")
	}
}

func TestMySQLRecordHistoryRestoreFailureRollsBackEverything(t *testing.T) {
	f := newMutationFixture(t)
	row := f.create("HISTORY-ROLLBACK")
	path := "/instances/" + row.ID
	created := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history", nil, nil, 200)).Data[0].ID
	updated := mutationDecode[c.Instance](t, f.call("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{testFieldPrice: raw("1.001")}}, row.ETag, 200))
	trigger := physical("history_fail_", c.NewID())
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE INSERT ON af_data_record_history FOR EACH ROW BEGIN IF NEW.tenant_id='" + f.p.TenantID + "' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected history failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	req := c.RecordHistoryRestoreRequest{FieldIDs: []string{testFieldPrice}, IdempotencyKey: c.NewID()}
	historyRequest(t, f, "POST", path+"/history/"+created+"/restore", req, map[string]string{"If-Match": strconv.Quote(updated.ETag)}, 500)
	current := mutationDecode[c.Instance](t, f.call("GET", path, nil, "", 200))
	if current.ETag != updated.ETag || string(current.Values[testFieldPrice]) != `"1.001"` {
		t.Fatal("failed history audit changed business record")
	}
	var count int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_write_receipts WHERE tenant_id=? AND operation='history_restore'", f.p.TenantID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed restore retained receipt: %d %v", count, err)
	}
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	recovered := mutationDecode[c.RecordHistoryRestoreResult](t, historyRequest(t, f, "POST", path+"/history/"+created+"/restore", req, map[string]string{"If-Match": strconv.Quote(updated.ETag)}, 200))
	if string(recovered.Instance.Values[testFieldPrice]) != "null" {
		t.Fatal("failed operation could not recover with original intent")
	}
}

func TestMySQLRecordHistoryRestoreNewRowPolicy(t *testing.T) {
	f := newMutationFixture(t)
	row := f.create("HISTORY-NEW-POLICY")
	path := "/instances/" + row.ID
	first := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history", nil, nil, 200)).Data[0].ID
	updated := mutationDecode[c.Instance](t, f.call("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{testFieldPrice: raw("2.000")}}, row.ETag, 200))
	f.policy["instance.patch"] = c.Decision{Allow: true, State: "new-row-limit", ReadFields: []string{"*"}, WriteFields: []string{"*"}, NewRowFilter: &c.Expression{Op: "gt", Field: testFieldPrice, Value: raw("0.000")}}
	req := c.RecordHistoryRestoreRequest{FieldIDs: []string{testFieldPrice}, IdempotencyKey: c.NewID()}
	historyRequest(t, f, "POST", path+"/history/"+first+"/restore", req, map[string]string{"If-Match": strconv.Quote(updated.ETag)}, 403)
	current := mutationDecode[c.Instance](t, f.call("GET", path, nil, "", 200))
	if current.ETag != updated.ETag {
		t.Fatal("new-row denial did not roll back")
	}
}

func TestMySQLRecordHistoryRestoreConcurrency(t *testing.T) {
	f := newMutationFixture(t)
	row := f.create("CONCURRENT-HISTORY")
	path := "/instances/" + row.ID
	initial := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history", nil, nil, 200)).Data[0].ID
	updated := mutationDecode[c.Instance](t, f.call("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{testFieldPrice: raw("3.001")}}, row.ETag, 200))
	for _, sameKey := range []bool{true, false} {
		key := c.NewID()
		var wg sync.WaitGroup
		responses := make(chan *httptest.ResponseRecorder, 2)
		for range 2 {
			intent := key
			if !sameKey {
				intent = c.NewID()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				body, _ := json.Marshal(c.RecordHistoryRestoreRequest{FieldIDs: []string{testFieldPrice}, IdempotencyKey: intent})
				r := httptest.NewRequest("POST", "/data/schemas/"+f.current.Definition.ID+path+"/history/"+initial+"/restore", bytes.NewReader(body))
				r.Header.Set("If-Match", strconv.Quote(updated.ETag))
				r = r.WithContext(platform.WithPrincipal(context.Background(), f.p))
				w := httptest.NewRecorder()
				f.handler.ServeHTTP(w, r)
				responses <- w
			}()
		}
		wg.Wait()
		close(responses)
		codes := map[int]int{}
		replays := 0
		for response := range responses {
			codes[response.Code]++
			if response.Code == 200 {
				var result c.RecordHistoryRestoreResult
				if json.Unmarshal(response.Body.Bytes(), &result) != nil {
					t.Fatal("invalid concurrency response")
				}
				if result.Replayed {
					replays++
				}
			}
		}
		if sameKey && (codes[200] != 2 || replays != 1) || !sameKey && (codes[200] != 1 || codes[412] != 1) {
			t.Fatalf("sameKey=%v results=%v replays=%d", sameKey, codes, replays)
		}
		current := mutationDecode[c.Instance](t, f.call("GET", path, nil, "", 200))
		updated = mutationDecode[c.Instance](t, f.call("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{testFieldPrice: raw("3.001")}}, current.ETag, 200))
	}
}

func TestMySQLRecordHistoryPolicyAfterSchemaAddition(t *testing.T) {
	f := newMutationFixture(t)
	row := f.create("HISTORIC-SCHEMA")
	schema := *f.current.Definition.Schema
	schema.Properties = append(slices.Clone(schema.Properties), c.Property{ID: c.NewID(), Name: "新增属性", DataType: "string", Nullable: true})
	err := f.engine.WithTx(context.Background(), func(tx *sql.Tx) error {
		if err := historyRowAllowed(context.Background(), &platformMutationStore{tx: tx}, &schema, &row, &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}); err != nil {
			return err
		}
		if err := historyRowAllowed(context.Background(), &platformMutationStore{tx: tx}, &schema, &row, &c.Expression{Op: "isNull", Field: schema.Properties[len(schema.Properties)-1].ID}); err == nil {
			t.Fatal("missing historical policy input was fabricated")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMySQLRecordHistoryHiddenPageCanContinue(t *testing.T) {
	f := newMutationFixture(t)
	row := f.create("HISTORY-PAGE")
	before, _ := json.Marshal(row)
	after := row
	after.Values = map[string]json.RawMessage{testFieldCode: raw("HISTORY-PAGE"), testFieldDept: raw("D1"), testFieldPrice: raw("1.000")}
	afterJSON, _ := json.Marshal(after)
	var marks []string
	var args []any
	for ordinal := 2; ordinal <= 202; ordinal++ {
		marks = append(marks, "(?,?,?,?,?,?,?,?,?,?,UTC_TIMESTAMP(6))")
		args = append(args, f.p.TenantID, f.current.Definition.ID, row.ID, c.NewID(), ordinal, "update", f.p.Subject, f.current.ETag, string(before), string(afterJSON))
	}
	if _, err := f.engine.DB().Exec("INSERT INTO af_data_record_history (tenant_id,schema_id,entity_id,id,ordinal,operation,actor_id,schema_digest,before_json,after_json,created_at) VALUES "+strings.Join(marks, ","), args...); err != nil {
		t.Fatal(err)
	}
	f.policy["instance.read"] = c.Decision{Allow: true, State: "code-only", ReadFields: []string{testFieldCode}}
	path := "/instances/" + row.ID + "/history?limit=1"
	first := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path, nil, nil, 200))
	if len(first.Data) != 0 || !first.HasMore || first.NextCursor == "" {
		t.Fatal("hidden history did not produce bounded continuation")
	}
	second := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"&cursor="+first.NextCursor, nil, nil, 200))
	if len(second.Data) != 1 || second.HasMore || second.Data[0].Operation != "create" {
		t.Fatal("continuation lost the visible original creation")
	}
}

func TestMySQLRecordHistoryNoOpRestoreAuditVisibility(t *testing.T) {
	f := newMutationFixture(t)
	row := f.create("HISTORY-NO-OP")
	path := "/instances/" + row.ID
	initial := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history", nil, nil, 200)).Data[0].ID
	req := c.RecordHistoryRestoreRequest{FieldIDs: []string{testFieldDept}, IdempotencyKey: c.NewID()}
	historyRequest(t, f, "POST", path+"/history/"+initial+"/restore", req, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 200)
	page := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history", nil, nil, 200))
	if len(page.Data) != 2 || page.Data[0].Operation != c.RecordHistoryRestore || page.Data[0].RestoredFrom != initial || len(page.Data[0].ChangedFieldIDs) != 0 {
		t.Fatalf("no-op restore is missing from the readable audit: %+v", page)
	}
	revision := page.Data[0].ID
	detail := mutationDecode[c.RecordHistoryDetail](t, historyRequest(t, f, "GET", path+"/history/"+revision, nil, nil, 200))
	if len(detail.Changes) != 0 || detail.Entry.ChangedFieldIDs == nil || len(detail.Entry.ChangedFieldIDs) != 0 {
		t.Fatalf("no-op restore fabricated changes: %+v", detail)
	}
	f.policy["instance.read"] = c.Decision{Allow: true, State: "code-only", ReadFields: []string{testFieldCode}}
	page = mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"/history", nil, nil, 200))
	if len(page.Data) != 1 || page.Data[0].ID != initial {
		t.Fatal("partially hidden snapshot disclosed no-op restore")
	}
	historyRequest(t, f, "GET", path+"/history/"+revision, nil, nil, 404)
	f.policy["instance.read"] = c.Decision{Allow: true, State: "all", ReadFields: []string{"*"}}
	f.current.Definition.Schema.Properties[1].Deprecated = true
	historyRequest(t, f, "GET", path+"/history/"+revision, nil, nil, 404)
}

func TestMySQLRecordHistoryLargeSnapshotPagination(t *testing.T) {
	largeFields := []string{c.NewID(), c.NewID(), c.NewID()}
	f := newMutationFixture(t, func(d *c.Definition) {
		for i, id := range largeFields {
			d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: id, Name: "正文" + strconv.Itoa(i), DataType: "longtext", Nullable: true})
		}
	})
	row := f.create("HISTORY-LARGE")
	path := "/instances/" + row.ID + "/history"
	initial := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path, nil, nil, 200)).Data[0].ID
	// Construct valid-sized historical field snapshots directly so this test
	// targets read pagination rather than repeated large write requests.
	large := row
	large.Values = make(map[string]json.RawMessage, len(row.Values))
	for id, value := range row.Values {
		large.Values[id] = value
	}
	for _, id := range largeFields {
		large.Values[id] = raw(strings.Repeat("x", 3<<20))
	}
	var revisions []string
	for ordinal := 2; ordinal <= 3; ordinal++ {
		before, err := json.Marshal(large)
		if err != nil {
			t.Fatal(err)
		}
		large.Values[testFieldDept] = raw("D" + strconv.Itoa(ordinal))
		after, err := json.Marshal(large)
		if err != nil {
			t.Fatal(err)
		}
		id := c.NewID()
		revisions = append(revisions, id)
		_, err = f.engine.DB().Exec(`INSERT INTO af_data_record_history
(tenant_id,schema_id,entity_id,id,ordinal,operation,actor_id,schema_digest,before_json,after_json,created_at)
VALUES (?,?,?,?,?,'update',?,?,?,?,UTC_TIMESTAMP(6))`, f.p.TenantID, f.current.Definition.ID, row.ID, id, ordinal,
			f.p.Subject, f.current.ETag, string(before), string(after))
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, limit := range []int{1, 2} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			first := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"?limit="+strconv.Itoa(limit), nil, nil, 200))
			if len(first.Data) != 1 || first.Data[0].ID != revisions[1] || !first.HasMore {
				t.Fatalf("large valid first page failed: %+v", first)
			}
			second := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"?limit="+strconv.Itoa(limit)+"&cursor="+first.NextCursor, nil, nil, 200))
			if len(second.Data) < 1 || second.Data[0].ID != revisions[0] {
				t.Fatalf("large continuation lost a revision: %+v", second)
			}
			if limit == 2 && (len(second.Data) != 2 || second.Data[1].ID != initial || second.HasMore) {
				t.Fatalf("partial budget page did not resume exactly: %+v", second)
			}
			if limit == 1 {
				third := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f, "GET", path+"?limit=1&cursor="+second.NextCursor, nil, nil, 200))
				if len(third.Data) != 1 || third.Data[0].ID != initial || third.HasMore {
					t.Fatalf("last creation revision lost: %+v", third)
				}
			}
		})
	}
}
