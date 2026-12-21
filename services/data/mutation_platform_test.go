package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLManagedMutations(t *testing.T) {
	testManagedMutations(t, "mysql")
}

func TestPostgreSQLManagedMutations(t *testing.T) {
	testManagedMutations(t, "postgresql")
}

type managedMutationTest struct {
	t        *testing.T
	db       *sql.DB
	postgres bool
	d        c.Definition
	p        c.Principal
	decision c.Decision
	app      http.Handler
}

func testManagedMutations(t *testing.T, driver string) {
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	run := func(name string, test func(*managedMutationTest), rules ...c.DataQualityRule) {
		t.Run(name, func(t *testing.T) {
			d := testDefinition()
			d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
			d.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "唯一编号", Unique: true, FieldIDs: []string{testFieldCode}}}
			d.Schema.QualityRules = rules
			createManagedReadTable(t, engine, d)
			f := &managedMutationTest{t: t, db: engine.DB(), postgres: driver == "postgresql", d: d,
				p:        c.Principal{TenantID: d.TenantID, Subject: c.NewID()},
				decision: c.Decision{Allow: true, ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: c.NewID()}}
			meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/metadata/definitions/"+d.ID || r.Header.Get("X-Tenant-ID") != d.TenantID {
					w.WriteHeader(404)
					return
				}
				writeJSON(w, 200, c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"})
			}))
			t.Cleanup(meta.Close)
			f.app = NewHandler(Config{Engine: engine, MetadataURL: meta.URL, ServiceToken: c.NewID(),
				Authorizer: authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
					if p.TenantID != d.TenantID || p.Subject != f.p.Subject || req.ResourceID != d.ID {
						return c.Decision{}, nil
					}
					return f.decision, nil
				})})
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				for _, table := range []string{"af_data_record_notices", "af_data_record_follows", "af_data_record_history", "af_data_outbox", "af_data_write_receipts", "af_data_idempotency"} {
					stmt := "DELETE FROM " + table + " WHERE tenant_id=? AND schema_id=?"
					if _, err := f.db.ExecContext(ctx, managedSQL(stmt, f.postgres), d.TenantID, d.ID); err != nil {
						t.Error("could not clean up managed mutation effects")
					}
				}
			})
			test(f)
		})
	}
	run("single_etag_history", (*managedMutationTest).single)
	run("unique_upsert", (*managedMutationTest).upsert)
	run("bulk_writes", (*managedMutationTest).bulk)
	run("atomic_rollback", (*managedMutationTest).rollback)
	run("concurrent_create_replay", (*managedMutationTest).concurrent)
	run("row_authorization_quality", (*managedMutationTest).authorization,
		qualityAssertion("编号限制", testFieldCode, "ne", "invalid", true))
	run("tenant_isolation", (*managedMutationTest).tenants)
}

func (f *managedMutationTest) request(method, suffix string, body []byte, condition string) *httptest.ResponseRecorder {
	ctx := platform.WithPrincipal(f.t.Context(), f.p)
	ctx = platform.WithSessionUser(ctx, c.User{TenantID: f.p.TenantID, ID: f.p.Subject, Enabled: true})
	r := httptest.NewRequestWithContext(ctx, method, "/data/schemas/"+f.d.ID+"/instances"+suffix, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if condition != "" {
		r.Header.Set("If-Match", condition)
	}
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	return w
}

func (f *managedMutationTest) call(method, suffix string, input any, condition string, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	var body []byte
	if input != nil {
		body = mustMutationJSON(f.t, input)
	}
	w := f.request(method, suffix, body, condition)
	if w.Code != status {
		f.t.Fatalf("%s mutation returned HTTP %d, want %d", method, w.Code, status)
	}
	if status == 204 && w.Body.Len() != 0 {
		f.t.Fatal("delete returned unexpected content")
	}
	return w
}

func (f *managedMutationTest) instance(w *httptest.ResponseRecorder) c.Instance {
	f.t.Helper()
	row := mutationDecode[c.Instance](f.t, w)
	if row.SchemaID != f.d.ID || !uuidPattern.MatchString(row.ID) || row.ETag == "" || w.Header().Get("ETag") != strconv.Quote(row.ETag) {
		f.t.Fatal("invalid instance identity or strong ETag")
	}
	return row
}

func (f *managedMutationTest) create(code string) c.Instance {
	f.t.Helper()
	req := c.WriteRequest{Values: mutationValues(code), IdempotencyKey: c.NewID()}
	return f.instance(f.call("POST", "", req, "", 201))
}

func (f *managedMutationTest) match(code string) *c.WriteMatch {
	return &c.WriteMatch{IndexID: f.d.Schema.Indexes[0].ID, Values: map[string]json.RawMessage{testFieldCode: raw(code)}}
}

func (f *managedMutationTest) count(stmt string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRowContext(f.t.Context(), managedSQL(stmt, f.postgres), args...).Scan(&n); err != nil {
		f.t.Fatal("could not count managed mutation effects")
	}
	return n
}

// Each committed item emits one revision and one event. A create uses the
// original single-create receipt table, while a batch has one shared receipt.
func (f *managedMutationTest) effects(rows, changes, creates, receipts int) {
	f.t.Helper()
	if f.count("SELECT COUNT(*) FROM "+quote(tableName(f.d.ID))+" WHERE tenant_id=?", f.d.TenantID) != rows {
		f.t.Fatal("unexpected number of managed rows")
	}
	for table, expected := range map[string]int{"af_data_record_history": changes, "af_data_outbox": changes,
		"af_data_idempotency": creates, "af_data_write_receipts": receipts} {
		if f.count("SELECT COUNT(*) FROM "+table+" WHERE tenant_id=? AND schema_id=?", f.d.TenantID, f.d.ID) != expected {
			f.t.Fatalf("unexpected count in %s", table)
		}
	}
}

func (f *managedMutationTest) single() {
	t := f.t
	row := f.create("single")
	f.effects(1, 1, 1, 0)
	path, tag := "/"+row.ID, strconv.Quote(row.ETag)
	follower := c.NewID()
	for _, subject := range []string{follower, f.p.Subject} {
		stmt := "INSERT INTO af_data_record_follows (tenant_id,schema_id,entity_id,subject_id) VALUES (?,?,?,?)"
		if _, err := f.db.ExecContext(t.Context(), managedSQL(stmt, f.postgres), f.d.TenantID, f.d.ID, row.ID, subject); err != nil {
			t.Fatal("could not add test follower")
		}
	}
	patch := c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw("D2"), testFieldPrice: raw("12.345")}}
	f.call("PATCH", path, patch, "", 428)
	f.call("PATCH", path, patch, "W/"+tag, 428)
	next := f.instance(f.call("PATCH", path, patch, tag, 200))
	if next.ID != row.ID || next.ETag == row.ETag {
		t.Fatal("patch did not preserve ID and rotate the ETag")
	}
	f.call("PATCH", path, patch, tag, 412)
	f.call("DELETE", path, nil, tag, 412)
	actual := f.instance(f.call("GET", path, nil, "", 200))
	if actual.ETag != next.ETag || !bytes.Equal(actual.Values[testFieldPrice], raw("12.345")) || !bytes.Equal(actual.Values[testFieldDept], raw("D2")) {
		t.Fatal("stale writes changed the revised instance")
	}
	f.effects(1, 2, 1, 0)
	notices := "SELECT COUNT(*) FROM af_data_record_notices WHERE tenant_id=? AND schema_id=? AND entity_id=?"
	if f.count(notices, f.d.TenantID, f.d.ID, row.ID) != 1 || f.count(notices+" AND subject_id=?", f.d.TenantID, f.d.ID, row.ID, follower) != 1 {
		t.Fatal("expected exactly one notification to the other follower")
	}
	f.call("DELETE", path, nil, strconv.Quote(next.ETag), 204)
	f.call("GET", path, nil, "", 404)
	f.effects(0, 3, 1, 0)
	if f.count(notices, f.d.TenantID, f.d.ID, row.ID) != 0 {
		t.Fatal("deleted instance retained notices")
	}
	for i, op := range []string{c.RecordHistoryCreate, c.RecordHistoryUpdate, c.RecordHistoryDelete} {
		if f.count("SELECT COUNT(*) FROM af_data_record_history WHERE tenant_id=? AND schema_id=? AND entity_id=? AND ordinal=? AND operation=? AND actor_id=?",
			f.d.TenantID, f.d.ID, row.ID, i+1, op, f.p.Subject) != 1 {
			t.Fatal("incorrect revision order, operation or actor")
		}
	}
	for _, event := range []string{"instance.created", "instance.updated", "instance.deleted"} {
		if f.count("SELECT COUNT(*) FROM af_data_outbox WHERE tenant_id=? AND schema_id=? AND entity_id=? AND event_type=?",
			f.d.TenantID, f.d.ID, row.ID, event) != 1 {
			t.Fatal("missing or duplicated instance event")
		}
	}
}

func (f *managedMutationTest) upsert() {
	t := f.t
	req := c.UpsertRequest{Match: *f.match("unique"), Values: map[string]json.RawMessage{testFieldDept: raw("D1")}, IdempotencyKey: c.NewID()}
	write := func(condition string, status int) c.WriteResult {
		t.Helper()
		w := f.call("POST", "/upsert", req, condition, status)
		item := mutationDecode[c.WriteResult](t, w)
		if item.SchemaID != f.d.ID || item.ID == "" || item.ETag == "" || w.Header().Get("ETag") != strconv.Quote(item.ETag) {
			t.Fatal("invalid upsert receipt")
		}
		return item
	}
	first := write("", 201)
	again := write("", 200)
	if first.Outcome != "created" || again.ID != first.ID || again.ETag != first.ETag || !bytes.Equal(first.Values[testFieldCode], raw("unique")) {
		t.Fatal("unique-key creation or replay changed identity")
	}
	req.IdempotencyKey = c.NewID()
	req.Values[testFieldDept] = raw("D2")
	f.call("POST", "/upsert", req, "", 428)
	next := write(strconv.Quote(first.ETag), 200)
	if next.Outcome != "updated" || next.ID != first.ID || next.ETag == first.ETag || !bytes.Equal(next.Values[testFieldDept], raw("D2")) {
		t.Fatal("conditional upsert did not update the matched row")
	}
	req.IdempotencyKey = c.NewID()
	f.call("POST", "/upsert", req, strconv.Quote(first.ETag), 412)
	req.Values[testFieldCode] = raw("different")
	f.call("POST", "/upsert", req, strconv.Quote(next.ETag), 422)
	f.effects(1, 2, 0, 2)
}

func (f *managedMutationTest) bulk() {
	t := f.t
	write := func(op string, req c.BulkWriteRequest, replay bool) []c.WriteResult {
		t.Helper()
		w := f.call("POST", "/bulk-"+op, req, "", 200)
		result := mutationDecode[c.BulkWriteResult](t, w)
		if !result.Atomic || !result.Committed || result.Replayed != replay || result.SchemaID != f.d.ID || len(result.Results) != len(req.Items) {
			t.Fatal("incorrect batch receipt")
		}
		for i, item := range result.Results {
			if item.ClientKey != req.Items[i].ClientKey || item.ID == "" || item.SchemaID != f.d.ID {
				t.Fatal("batch lost request order or identity")
			}
		}
		return result.Results
	}
	req := c.BulkWriteRequest{IdempotencyKey: c.NewID(), Items: []c.BulkWriteItem{
		{ClientKey: "one", Values: mutationValues("A")}, {ClientKey: "two", Values: mutationValues("B")},
	}}
	created := write("create", req, false)
	replayed := write("create", req, true)
	for i, item := range created {
		if item.Outcome != "created" || item.ETag == "" || replayed[i].ID != item.ID || replayed[i].ETag != item.ETag {
			t.Fatal("batch creation replay changed the result")
		}
		req.Items[i] = c.BulkWriteItem{ClientKey: item.ClientKey, ID: item.ID, IfMatch: strconv.Quote(item.ETag),
			Values: map[string]json.RawMessage{testFieldDept: raw("D2")}}
	}
	f.effects(2, 2, 0, 1)
	req.IdempotencyKey = c.NewID()
	updated := write("update", req, false)
	for i, item := range updated {
		if item.Outcome != "updated" || item.ID != created[i].ID || item.ETag == created[i].ETag || !bytes.Equal(item.Values[testFieldDept], raw("D2")) {
			t.Fatal("batch update changed identity or lost a revision")
		}
	}
	req = c.BulkWriteRequest{IdempotencyKey: c.NewID(), ConflictPolicy: "overwrite", Items: []c.BulkWriteItem{
		{ClientKey: "one", Match: f.match("A"), Values: map[string]json.RawMessage{testFieldDept: raw("D3")}},
		{ClientKey: "three", Match: f.match("C"), Values: map[string]json.RawMessage{testFieldDept: raw("D1")}},
	}}
	merged := write("upsert", req, false)
	if merged[0].ID != updated[0].ID || merged[0].Outcome != "updated" || merged[1].Outcome != "created" ||
		!bytes.Equal(merged[0].Values[testFieldDept], raw("D3")) || !bytes.Equal(merged[1].Values[testFieldCode], raw("C")) {
		t.Fatal("batch upsert chose the wrong branches")
	}
	f.effects(3, 6, 0, 3)
	req = c.BulkWriteRequest{IdempotencyKey: c.NewID()}
	for _, item := range []c.WriteResult{merged[0], updated[1], merged[1]} {
		req.Items = append(req.Items, c.BulkWriteItem{ClientKey: item.ClientKey, ID: item.ID, IfMatch: strconv.Quote(item.ETag)})
	}
	for _, replay := range []bool{false, true} {
		for i, item := range write("delete", req, replay) {
			if item.ID != req.Items[i].ID || item.Outcome != "deleted" || item.ETag != "" || len(item.Values) != 0 {
				t.Fatal("batch delete receipt changed identity or exposed prior data")
			}
		}
	}
	f.effects(0, 9, 0, 4)
}

func (f *managedMutationTest) rollback() {
	t := f.t
	a, b := f.create("A"), f.create("B")
	conflict := c.BulkWriteRequest{IdempotencyKey: c.NewID(), Items: []c.BulkWriteItem{
		{ClientKey: "new", Values: mutationValues("C")}, {ClientKey: "duplicate", Values: mutationValues("A")},
	}}
	f.call("POST", "/bulk-create", conflict, "", 409)
	f.effects(2, 2, 2, 0)
	// The engine locks ID matches in ascending order. Fail the second item
	// after the first row, history entry and event have already been written.
	if a.ID > b.ID {
		a, b = b, a
	}
	change := map[string]json.RawMessage{testFieldDept: raw("D2")}
	req := c.BulkWriteRequest{IdempotencyKey: c.NewID(), Items: []c.BulkWriteItem{
		{ClientKey: "one", ID: a.ID, IfMatch: strconv.Quote(a.ETag), Values: change},
		{ClientKey: "two", ID: b.ID, IfMatch: strconv.Quote(c.NewID()), Values: change},
	}}
	f.call("POST", "/bulk-update", req, "", 412)
	f.effects(2, 2, 2, 0)
	for _, old := range []c.Instance{a, b} {
		actual := f.instance(f.call("GET", "/"+old.ID, nil, "", 200))
		if actual.ETag != old.ETag || !bytes.Equal(actual.Values[testFieldDept], raw("D1")) {
			t.Fatal("failed batch partially modified a row")
		}
	}
	req.Items[1].IfMatch = strconv.Quote(b.ETag)
	nonAtomic := false
	req.Atomic = &nonAtomic
	f.call("POST", "/bulk-update", req, "", 422)
	f.effects(2, 2, 2, 0)
	req.Atomic = nil
	f.call("POST", "/bulk-update", req, "", 200)
	f.effects(2, 4, 2, 1)
}

func (f *managedMutationTest) concurrent() {
	t := f.t
	req := c.WriteRequest{IdempotencyKey: c.NewID(), Values: mutationValues("same")}
	body := mustMutationJSON(t, req)
	const workers = 4
	var responses [workers]*httptest.ResponseRecorder
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range responses {
		wg.Go(func() {
			<-start
			responses[i] = f.request("POST", "", body, "")
		})
	}
	close(start)
	wg.Wait()
	var first c.Instance
	created := 0
	for i, w := range responses {
		switch w.Code {
		case 201:
			created++
		case 200:
		default:
			t.Fatalf("concurrent create returned HTTP %d", w.Code)
		}
		row := f.instance(w)
		if i == 0 {
			first = row
		}
		if row.ID != first.ID || row.ETag != first.ETag || !bytes.Equal(row.Values[testFieldCode], raw("same")) {
			t.Fatal("same-key responses disagree")
		}
	}
	if created != 1 {
		t.Fatal("expected exactly one original create")
	}
	req.Values = mutationValues("changed")
	w := f.call("POST", "", req, "", 409)
	if mutationDecode[c.Error](t, w).Code != "idempotency_conflict" {
		t.Fatal("changed intent was not rejected as a key conflict")
	}
	f.effects(1, 1, 1, 0)
}

func (f *managedMutationTest) authorization() {
	t := f.t
	invalid := c.WriteRequest{IdempotencyKey: c.NewID(), Values: mutationValues("invalid")}
	if mutationDecode[c.Error](t, f.call("POST", "", invalid, "", 422)).Code != "quality_violation" {
		t.Fatal("enforced assertion did not reject invalid data")
	}
	f.effects(0, 0, 0, 0)
	hidden := c.WriteRequest{IdempotencyKey: c.NewID(), Values: mutationValues("hidden")}
	hidden.Values[testFieldDept] = raw("D2")
	old := f.instance(f.call("POST", "", hidden, "", 201))
	f.decision.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}
	f.decision.NewRowFilter = f.decision.RowFilter
	f.decision.State = c.NewID()
	f.call("POST", "", hidden, "", 403)
	hidden.IdempotencyKey = c.NewID()
	hidden.Values[testFieldCode] = raw("blocked")
	f.call("POST", "", hidden, "", 403)
	path, tag := "/"+old.ID, strconv.Quote(old.ETag)
	f.call("PATCH", path, c.WriteRequest{Values: mutationValues("replacement")}, tag, 404)
	f.call("DELETE", path, nil, tag, 404)
	up := c.UpsertRequest{Match: *f.match("hidden"), Values: map[string]json.RawMessage{testFieldDept: raw("D1")},
		ConflictPolicy: "overwrite", IdempotencyKey: c.NewID()}
	f.call("POST", "/upsert", up, "", 409)
	allowed := f.create("allowed")
	patch := c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw("D2")}}
	f.call("PATCH", "/"+allowed.ID, patch, strconv.Quote(allowed.ETag), 403)
	f.decision.WriteFields = []string{testFieldDept}
	f.decision.State = c.NewID()
	patch.Values = map[string]json.RawMessage{testFieldCode: raw("renamed")}
	if mutationDecode[c.Error](t, f.call("PATCH", "/"+allowed.ID, patch, strconv.Quote(allowed.ETag), 403)).Code != "forbidden_field" {
		t.Fatal("expected field-level write denial")
	}
	f.effects(2, 2, 2, 0)
}

func (f *managedMutationTest) tenants() {
	t := f.t
	other, foreignID, foreignTag := c.NewID(), c.NewID(), c.NewID()
	table := quote(tableName(f.d.ID))
	stmt := "INSERT INTO " + table + " (tenant_id,id,etag," + quote(columnName(testFieldCode)) + "," + quote(columnName(testFieldDept)) + ") VALUES (?,?,?,?,?)"
	if _, err := f.db.ExecContext(t.Context(), managedSQL(stmt, f.postgres), other, foreignID, foreignTag, "shared", "D2"); err != nil {
		t.Fatal("could not seed other tenant row")
	}
	condition := strconv.Quote(foreignTag)
	f.call("PATCH", "/"+foreignID, c.WriteRequest{Values: mutationValues("changed")}, condition, 404)
	f.call("DELETE", "/"+foreignID, nil, condition, 404)
	req := c.UpsertRequest{Match: *f.match("shared"), Values: map[string]json.RawMessage{testFieldDept: raw("D1")},
		IdempotencyKey: c.NewID(), ConflictPolicy: "overwrite"}
	item := mutationDecode[c.WriteResult](t, f.call("POST", "/upsert", req, "", 201))
	if item.Outcome != "created" || item.ID == foreignID || item.ID == "" {
		t.Fatal("unique match crossed tenants")
	}
	if f.count("SELECT COUNT(*) FROM "+table+" WHERE tenant_id=? AND id=? AND etag=? AND "+quote(columnName(testFieldDept))+"=?",
		other, foreignID, foreignTag, "D2") != 1 {
		t.Fatal("other tenant row changed")
	}
	f.effects(1, 1, 0, 1)
}
