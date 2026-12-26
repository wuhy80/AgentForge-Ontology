package data

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func newFulltextRebuildFixture(t *testing.T, engine *storage.Engine) *mutationFixture {
	t.Helper()
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	d.Schema.Indexes = []c.Index{
		{ID: c.NewID(), Name: "编码全文", Type: "fulltext", FieldIDs: []string{testFieldCode}},
		{ID: c.NewID(), Name: "金额索引", FieldIDs: []string{testFieldPrice}},
		{ID: c.NewID(), Name: "部门全文", Type: "fulltext", FieldIDs: []string{testFieldDept}},
	}
	f := &mutationFixture{t: t, engine: engine, p: c.Principal{TenantID: d.TenantID, Subject: c.NewID()},
		current: c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"}}
	f.core = newDataHandler(Config{Engine: engine, MetadataURL: "http://metadata.invalid",
		HTTPClient: &http.Client{Transport: createTimingMetadata(mustMutationJSON(t, f.current))}})
	f.handler = f.core.routes()
	return f
}

func TestFulltextRebuildRequestGuards(t *testing.T) {
	f := newFulltextRebuildFixture(t, nil)
	path := "/data/schemas/" + f.current.Definition.ID + "/search-index/rebuild"
	tag := strconv.Quote(f.current.ETag)
	f.core.cfg.Authorizer = authorizerFunc(func(context.Context, c.Principal, c.AuthorizationRequest) (c.Decision, error) {
		t.Fatal("invalid request reached authorization")
		return c.Decision{}, nil
	})
	anonymous := httptest.NewRecorder()
	f.handler.ServeHTTP(anonymous, httptest.NewRequest("POST", path, nil))
	if anonymous.Code != 401 {
		t.Fatal("missing identity did not fail before decoding the request")
	}
	for _, tc := range []struct {
		body string
		tags []string
		want int
	}{
		{"{}", nil, 412},
		{"{}", []string{"*"}, 412},
		{"{}", []string{f.current.ETag}, 412},
		{"{}", []string{"W/" + tag}, 412},
		{"{}", []string{tag + ", " + tag}, 412},
		{"{}", []string{tag, tag}, 412},
		{"null", []string{tag}, 400},
		{`{"force":true}`, []string{tag}, 400},
	} {
		r := httptest.NewRequest("POST", path, strings.NewReader(tc.body))
		for _, value := range tc.tags {
			r.Header.Add("If-Match", value)
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r.WithContext(platform.WithPrincipal(r.Context(), f.p)))
		if w.Code != tc.want {
			t.Fatalf("body %s, If-Match %q: got %d, want %d", tc.body, tc.tags, w.Code, tc.want)
		}
	}
}

func TestPostgreSQLFulltextRebuildAndRollback(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	f := newFulltextRebuildFixture(t, engine)
	d, tag := f.current.Definition, f.current.ETag
	createManagedReadTable(t, engine, d)
	db, ctx := engine.DB(), t.Context()
	spec, err := postgresManagedTable(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.indexes) != 4 || spec.indexes[0].fulltext || !spec.indexes[1].fulltext || spec.indexes[2].fulltext || !spec.indexes[3].fulltext {
		t.Fatal("expected one primary key, one ordinary index and two fulltext indexes")
	}
	table := "public." + pgManagedIdent(spec.name)
	row := c.NewID()
	seed := managedReadFixture{engine: engine, d: d}
	rowTag := seed.insert(t, d.TenantID, row, map[string]any{testFieldCode: "知识图谱", testFieldDept: "研发部门"})
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, name := range []string{"af_data_schema_family_members", "af_data_schema_families", "af_data_outbox"} {
			if _, err := db.ExecContext(cleanup, "DELETE FROM public."+name+" WHERE tenant_id=$1", d.TenantID); err != nil {
				t.Errorf("clean up %s: %T", name, err)
			}
		}
	})
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatalf("set up rebuild fixture: %T, state %s", err, postgresErrorCode(err))
		}
	}

	// A transactional REINDEX replaces the index file but keeps its OID.
	// Check all indexes, including the primary key and the ordinary B-tree.
	type indexState struct{ oid, file int64 }
	snapshot := func(events int) map[string]indexState {
		t.Helper()
		var ready, intact bool
		var count int
		err := db.QueryRowContext(ctx, `SELECT status='ready' AND digest=$3 AND storage_signature=$4,
			EXISTS (SELECT FROM `+table+` WHERE tenant_id=$1 AND id=$5 AND etag=$6 AND `+
			pgManagedIdent(columnName(testFieldCode))+`='知识图谱' AND `+pgManagedIdent(columnName(testFieldDept))+`='研发部门'),
			(SELECT count(*) FROM public.af_data_outbox WHERE tenant_id=$1)
			FROM public.af_data_gates WHERE tenant_id=$1 AND definition_id=$2`,
			d.TenantID, d.ID, tag, storageSignature(d), row, rowTag).Scan(&ready, &intact, &count)
		if err != nil || !ready || !intact || count != events {
			t.Fatalf("gate or row changed, or unexpected audit count: ready=%t intact=%t events=%d err=%v", ready, intact, count, err)
		}
		state := map[string]indexState{}
		for _, ix := range spec.indexes {
			var s indexState
			err := db.QueryRowContext(ctx, `SELECT x.oid::bigint,x.relfilenode::bigint
				FROM pg_catalog.pg_index i JOIN pg_catalog.pg_class x ON x.oid=i.indexrelid
				WHERE i.indrelid=to_regclass($1) AND x.relname=$2 AND i.indisvalid AND i.indisready AND i.indislive`,
				table, ix.name).Scan(&s.oid, &s.file)
			if err != nil || s.file == 0 {
				t.Fatalf("missing or invalid index %s: %v", ix.name, err)
			}
			state[ix.name] = s
		}
		return state
	}
	before := snapshot(0)
	unchanged := func() {
		t.Helper()
		if !maps.Equal(before, snapshot(0)) {
			t.Fatal("failed rebuild changed the original indexes")
		}
	}
	const path = "/search-index/rebuild"
	reject := func(etag string, status int, code string) {
		t.Helper()
		w := f.call("POST", path, struct{}{}, etag, status)
		if got := mutationDecode[c.Error](t, w).Code; got != code {
			t.Fatalf("rebuild returned %q, want %q", got, code)
		}
	}
	calls, denyAt := 0, 1
	var nextMetadata *http.Client
	f.core.cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if p.Subject != f.p.Subject || p.TenantID != d.TenantID || req.Operation != "definition.publish" || req.Kind != c.KindSchema || req.ResourceID != d.ID {
			t.Fatal("unexpected rebuild authorization")
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 30*time.Second {
			t.Fatal("missing rebuild time limit")
		}
		calls++
		if nextMetadata != nil {
			f.core.client = nextMetadata
		}
		return c.Decision{Allow: calls != denyAt, State: "publish"}, nil
	})
	reject("", 412, "precondition_failed")
	reject("stale", 412, "precondition_failed")
	reject(tag, 403, "forbidden")
	unchanged()

	const setGate = "UPDATE public.af_data_gates SET status=$1 WHERE tenant_id=$2 AND definition_id=$3"
	exec(setGate, "prepared", d.TenantID, d.ID)
	reject(tag, 409, "mapping_unavailable")
	exec(setGate, "ready", d.TenantID, d.ID)
	const setSignature = "UPDATE public.af_data_gates SET storage_signature=$1 WHERE tenant_id=$2 AND definition_id=$3"
	exec(setSignature, digest("stale"), d.TenantID, d.ID)
	reject(tag, 409, "mapping_unavailable")
	exec(setSignature, storageSignature(d), d.TenantID, d.ID)
	exec(`WITH family AS (INSERT INTO public.af_data_schema_families
		(tenant_id,operation_id,root_id,manifest_digest,manifest_json,status)
		VALUES ($1,$2,$3,$4,'{}','preparing') RETURNING tenant_id,operation_id,root_id)
		INSERT INTO public.af_data_schema_family_members (tenant_id,definition_id,family_operation_id,member_operation_id)
		SELECT tenant_id,root_id,operation_id,$5 FROM family`, d.TenantID, c.NewID(), d.ID, tag, c.NewID())
	reject(tag, 409, "schema_family_reserved")
	exec("DELETE FROM public.af_data_schema_family_members WHERE tenant_id=$1", d.TenantID)
	exec("ALTER TABLE " + table + " ADD COLUMN unexpected integer")
	reject(tag, 422, "physical_schema_changed")
	exec("ALTER TABLE " + table + " DROP COLUMN unexpected")
	unchanged()

	// Change Metadata after admission, then revoke the publish permission in
	// a separate attempt. Both checks must still run before the audit write.
	changed := f.current
	changed.Definition.Name = "设备改名"
	changed.ETag = digest(changed.Definition)
	nextMetadata = &http.Client{Transport: createTimingMetadata(mustMutationJSON(t, changed))}
	reject(tag, 409, "definition_changed")
	f.core.client, nextMetadata = f.core.cfg.HTTPClient, nil
	unchanged()
	calls, denyAt = 0, 2
	reject(tag, 403, "forbidden")
	unchanged()

	// Inject a tenant-scoped failure in the last SQL write and retry with
	// the original strong ETag once the constraint is removed.
	calls, denyAt = 0, 0
	restore := f.failApprovalInserts("af_data_outbox")
	reject(tag, 503, "search_rebuild_incomplete")
	restore()
	if calls != 2 {
		t.Fatal("rebuild did not reach the final authorization before the audit failure")
	}
	unchanged()

	w := f.call("POST", path, struct{}{}, tag, 200)
	result := mutationDecode[map[string]string](t, w)
	if result["schemaId"] != d.ID || result["status"] != "ready" {
		t.Fatal("incorrect rebuild result")
	}
	after := snapshot(1)
	for _, ix := range spec.indexes {
		old, got := before[ix.name], after[ix.name]
		if old.oid != got.oid || (old.file != got.file) != ix.fulltext {
			t.Fatalf("unexpected index replacement for %s", ix.name)
		}
	}
	var payload []byte
	err = db.QueryRowContext(ctx, `SELECT payload FROM public.af_data_outbox
		WHERE tenant_id=$1 AND schema_id=$2 AND entity_id=$2 AND event_type='search.rebuilt'`, d.TenantID, d.ID).Scan(&payload)
	var event map[string]string
	if err != nil || json.Unmarshal(payload, &event) != nil || !maps.Equal(event, map[string]string{"actor": f.p.Subject, "schemaId": d.ID}) {
		t.Fatal("missing or incorrect search.rebuilt audit event")
	}
}
