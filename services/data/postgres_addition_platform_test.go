package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

type pgAdditionClient struct {
	t                             *testing.T
	app                           http.Handler
	tenant, service, cookie, csrf string
	current                       atomic.Pointer[c.CurrentDefinition]
}

func newPGAdditionClient(t *testing.T, engine *storage.Engine, d c.Definition) *pgAdditionClient {
	t.Helper()
	f := &pgAdditionClient{t: t, tenant: d.TenantID, service: c.NewID(), cookie: digest(c.NewID()), csrf: digest(c.NewID())}
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/metadata/definitions/"+d.ID ||
			r.Header.Get("Authorization") != "Bearer "+f.service || r.Header.Get("X-Tenant-ID") != f.tenant {
			w.WriteHeader(403)
			return
		}
		current := f.current.Load()
		if current == nil {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, current)
	}))
	t.Cleanup(meta.Close)
	user := c.User{ID: c.NewID(), TenantID: d.TenantID, Enabled: true}
	checker := transactionSessionFunc(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		if check.Token != f.cookie {
			return c.Session{}, nil
		}
		return c.Session{User: user, CSRFToken: f.csrf, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	auth := authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		allow := p.Subject == user.ID && p.TenantID == d.TenantID && req.ResourceID == d.ID
		return c.Decision{Allow: allow, State: "addition", ReadFields: []string{"*"}, WriteFields: []string{"*"}}, nil
	})
	cfg := Config{Engine: engine, ServiceToken: f.service, MetadataURL: meta.URL, SessionChecker: checker, Authorizer: auth, CursorSecret: c.NewID()}
	f.app = ProtectResources(platform.ProtectSessionRoutes(f.service, false, checker, NewHandler(cfg)))
	return f
}

func (f *pgAdditionClient) call(method, path string, body any, etag string, want int) *httptest.ResponseRecorder {
	f.t.Helper()
	var data []byte
	if body != nil {
		data = mustMutationJSON(f.t, body)
	}
	const origin = "http://workbench.test"
	r := httptest.NewRequestWithContext(f.t.Context(), method, origin+path, bytes.NewReader(data))
	r.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(path, "/internal/") {
		r.Header.Set("Authorization", "Bearer "+f.service)
		r.Header.Set("X-Tenant-ID", f.tenant)
	} else {
		r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: f.cookie})
		r.Header.Set("Origin", origin)
		r.Header.Set("X-CSRF-Token", f.csrf)
		if etag != "" {
			r.Header.Set("If-Match", strconv.Quote(etag))
		}
	}
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	if w.Code != want {
		var failure c.Error
		_ = json.Unmarshal(w.Body.Bytes(), &failure)
		f.t.Fatalf("%s %s returned HTTP %d (%s), want %d", method, path, w.Code, failure.Code, want)
	}
	return w
}

func (f *pgAdditionClient) publish(phase string, req c.PrepareRequest, want int, statusOrCode string) []string {
	f.t.Helper()
	var body any = req
	if phase == "activate" {
		body = c.ActivateRequest{DefinitionID: req.Definition.ID, OperationID: req.OperationID, Digest: req.Digest}
	}
	w := f.call("POST", "/internal/publications/"+phase, body, "", want)
	if want != 200 {
		if got := mutationDecode[c.Error](f.t, w).Code; got != statusOrCode {
			f.t.Fatalf("%s returned %q, want %q", phase, got, statusOrCode)
		}
		return nil
	}
	result := mutationDecode[c.PrepareResult](f.t, w)
	if result.OperationID != req.OperationID || result.Status != statusOrCode {
		f.t.Fatalf("%s returned a different operation or status %q, want %q", phase, result.Status, statusOrCode)
	}
	return result.Statements
}

func (f *pgAdditionClient) activate(req c.PrepareRequest) {
	f.t.Helper()
	f.current.Store(&c.CurrentDefinition{Definition: req.Definition, ETag: req.Digest, Status: "active"})
	f.publish("activate", req, 200, "ready")
}

func TestPostgreSQLManagedAddition(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	db, ctx := engine.DB(), t.Context()
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	d.Schema.Properties[1].Precision = 20
	table := "public." + pgManagedIdent(tableName(d.ID))
	f := newPGAdditionClient(t, engine, d)
	request := func(next c.Definition, previous string) c.PrepareRequest {
		return c.PrepareRequest{Definition: next, OperationID: c.NewID(), PreviousDigest: previous, Digest: digest(next)}
	}
	initial := request(d, "")
	f.publish("prepare", initial, 200, "prepared")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
			t.Error("could not remove addition test table")
		}
		for _, name := range []string{"af_data_record_notices", "af_data_record_follows", "af_data_record_history",
			"af_data_outbox", "af_data_write_receipts", "af_data_idempotency", "af_data_schema_migrations", "af_data_gates"} {
			if _, err := db.ExecContext(ctx, "DELETE FROM public."+name+" WHERE tenant_id=$1", d.TenantID); err != nil {
				t.Errorf("could not clean up %s", name)
			}
		}
	})
	f.activate(initial)

	path := "/data/schemas/" + d.ID + "/instances"
	instance := func(w *httptest.ResponseRecorder) c.Instance {
		t.Helper()
		row := mutationDecode[c.Instance](t, w)
		if row.SchemaID != d.ID || !uuidPattern.MatchString(row.ID) || row.ETag == "" || w.Header().Get("ETag") != strconv.Quote(row.ETag) {
			t.Fatal("invalid instance identity or strong ETag")
		}
		return row
	}
	create := func(code string, price any) c.WriteRequest {
		values := mutationValues(code)
		values[testFieldPrice] = raw(price)
		return c.WriteRequest{IdempotencyKey: c.NewID(), Values: values}
	}
	const price = "9007199254740993.001"
	first := instance(f.call("POST", path, create("A", price), "", 201))
	second := instance(f.call("POST", path, create("B", nil), "", 201))
	if first.ID == second.ID || !bytes.Equal(first.Values[testFieldPrice], raw(price)) || string(second.Values[testFieldPrice]) != "null" {
		t.Fatal("expected two distinct records with an exact decimal and a NULL")
	}

	// Inspect the physical rows even while the prepared gate blocks public reads.
	snapshot := func(req c.PrepareRequest, status string) string {
		t.Helper()
		spec, err := postgresManagedTable(req.Definition)
		if err != nil {
			t.Fatal("invalid expected table layout")
		}
		if err := engine.WithTx(ctx, func(tx *sql.Tx) error {
			return verifyPostgresManagedTable(ctx, tx, spec)
		}); err != nil {
			t.Fatalf("catalog does not match the %s definition", status)
		}
		var op, sum, previous, state, signature, rows string
		var body []byte
		err = db.QueryRowContext(ctx, `SELECT operation_id,digest,previous_digest,status,storage_signature,definition,
			(SELECT jsonb_agg(to_jsonb(r) ORDER BY r.id)::text FROM `+table+` r)
			FROM public.af_data_gates WHERE tenant_id=$1 AND definition_id=$2`, d.TenantID, d.ID).
			Scan(&op, &sum, &previous, &state, &signature, &body, &rows)
		var stored c.Definition
		if err != nil || op != req.OperationID || sum != req.Digest || previous != req.PreviousDigest || state != status ||
			signature != storageSignature(req.Definition) || json.Unmarshal(body, &stored) != nil || digest(stored) != req.Digest {
			t.Fatalf("unexpected gate or missing rows for %s publication", status)
		}
		return rows
	}

	reject := func(live, change c.PrepareRequest, want int, code string) {
		t.Helper()
		before := snapshot(live, "ready")
		for _, phase := range []string{"preview", "prepare"} {
			f.publish(phase, change, want, code)
			if snapshot(live, "ready") != before {
				t.Fatalf("%s changed records after rejecting %s", phase, code)
			}
		}
	}
	add := func(live, change c.PrepareRequest, indexOnly bool) {
		t.Helper()
		before := snapshot(live, "ready")
		plan := f.publish("preview", change, 200, "preview")
		if len(plan) == 0 || snapshot(live, "ready") != before {
			t.Fatal("expected a nonempty plan without preview side effects")
		}
		if applied := f.publish("prepare", change, 200, "prepared"); !slices.Equal(applied, plan) {
			t.Fatal("prepare did not apply the previewed plan")
		}
		prepared := snapshot(change, "prepared")
		if indexOnly && prepared != before {
			t.Fatal("index-only prepare changed records or ETags")
		}
		if blocked := f.call("GET", path+"/"+first.ID, nil, "", 409); mutationDecode[c.Error](t, blocked).Code != "mapping_unavailable" {
			t.Fatal("prepared gate did not block the old definition")
		}
		// Metadata still serves the previous digest until activate switches it.
		f.publish("activate", change, 409, "publication_conflict")
		if len(f.publish("prepare", change, 200, "prepared")) != 0 || snapshot(change, "prepared") != prepared {
			t.Fatal("prepared replay repeated the migration")
		}
		f.activate(change)
		if snapshot(change, "ready") != prepared {
			t.Fatal("activation changed the prepared rows")
		}
		f.publish("activate", change, 200, "ready")
		if len(f.publish("prepare", change, 200, "ready")) != 0 || snapshot(change, "ready") != prepared {
			t.Fatal("ready replay changed records or repeated DDL")
		}
	}

	// Both records have department D1. Preflight must detect duplicates in
	// existing columns as well as values projected by the pending backfill.
	for _, field := range []c.Property{
		{ID: testFieldDept},
		{ID: c.NewID(), Name: "同一默认值", DataType: "string", Default: raw("相同")},
		{ID: c.NewID(), Name: "部门副本", DataType: "string", Nullable: true, BackfillFromFieldID: testFieldDept},
	} {
		bad := cloneMigrationDefinition(d)
		if field.ID != testFieldDept {
			bad.Schema.Properties = append(bad.Schema.Properties, field)
		}
		bad.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "重复值唯一", Unique: true, FieldIDs: []string{field.ID}}}
		reject(initial, request(bad, initial.Digest), 422, "migration_unique_conflict")
	}
	bad := cloneMigrationDefinition(d)
	bad.Schema.Properties[0].DataType = "uuid"
	bad.Schema.Properties = append(bad.Schema.Properties, c.Property{ID: c.NewID(), Name: "附加列", DataType: "string", Nullable: true})
	reject(initial, request(bad, initial.Digest), 422, "unsupported_migration")
	bad = cloneMigrationDefinition(d)
	bad.Schema.Properties = append(bad.Schema.Properties, c.Property{ID: c.NewID(), Name: "缺省必填", DataType: "string", Required: true})
	reject(initial, request(bad, initial.Digest), 422, "unsupported_migration")
	bad = cloneMigrationDefinition(d)
	bad.Schema.Properties = append(bad.Schema.Properties, c.Property{ID: c.NewID(), Name: "精度不兼容", DataType: "decimal",
		Precision: 20, Scale: 2, Nullable: true, BackfillFromFieldID: testFieldPrice})
	reject(initial, request(bad, initial.Digest), 422, "invalid_schema_backfill")

	bad = cloneMigrationDefinition(d)
	bad.Schema.Properties[0].Deprecated = true
	bad.Schema.Properties = append(bad.Schema.Properties, c.Property{ID: c.NewID(), Name: "附注", DataType: "string", Nullable: true})
	reject(initial, request(bad, initial.Digest), 422, "unsupported_migration")

	next := cloneMigrationDefinition(d)
	note := c.Property{ID: c.NewID(), Name: "备注", DataType: "string", Nullable: true}
	label := c.Property{ID: c.NewID(), Name: "标签", DataType: "string", Required: true, Default: raw("初始'值")}
	copied := c.Property{ID: c.NewID(), Name: "价格副本", DataType: "decimal", Precision: 20, Scale: 3, Nullable: true, BackfillFromFieldID: testFieldPrice}
	next.Schema.Properties = append(next.Schema.Properties, note, label, copied)
	next.Schema.Indexes = []c.Index{
		{ID: c.NewID(), Name: "标签索引", FieldIDs: []string{label.ID}},
		{ID: c.NewID(), Name: "编码唯一", Unique: true, FieldIDs: []string{testFieldCode}},
	}
	added := request(next, initial.Digest)
	add(initial, added, false)
	for _, old := range []c.Instance{first, second} {
		row := instance(f.call("GET", path+"/"+old.ID, nil, "", 200))
		if row.ID != old.ID || row.ETag == old.ETag || string(row.Values[note.ID]) != "null" ||
			!bytes.Equal(row.Values[label.ID], label.Default) || !bytes.Equal(row.Values[copied.ID], old.Values[testFieldPrice]) {
			t.Fatal("incorrect backfill, identity or ETag after adding columns")
		}
		for id, value := range old.Values {
			if !bytes.Equal(row.Values[id], value) {
				t.Fatal("addition changed an existing field")
			}
		}
	}
	patch := c.WriteRequest{Values: map[string]json.RawMessage{note.ID: raw("过期修改")}}
	f.call("PATCH", path+"/"+first.ID, patch, first.ETag, 412)
	if duplicate := f.call("POST", path, create("A", price), "", 409); mutationDecode[c.Error](t, duplicate).Code != "constraint_conflict" {
		t.Fatal("new unique index did not reject a duplicate code")
	}

	// Both NULL notes are valid under a new PostgreSQL unique index.
	indexed := cloneMigrationDefinition(next)
	indexed.Schema.Indexes = append(indexed.Schema.Indexes, c.Index{ID: c.NewID(), Name: "备注唯一", Unique: true, FieldIDs: []string{note.ID}})
	reject(added, request(indexed, initial.Digest), 409, "publication_conflict")
	add(added, request(indexed, added.Digest), true)
	created := instance(f.call("POST", path, create("C", price), "", 201))
	if !bytes.Equal(created.Values[label.ID], label.Default) || string(created.Values[copied.ID]) != "null" {
		t.Fatal("new writes must apply defaults without repeating the one-time copy")
	}
}
