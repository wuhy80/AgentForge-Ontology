package data

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func TestMySQLManagedSavedReads(t *testing.T) {
	testManagedSavedReads(t, "mysql")
}

func TestPostgreSQLManagedSavedReads(t *testing.T) {
	testManagedSavedReads(t, "postgresql")
}

type managedSavedReaders struct {
	worker                *handler
	owner, subscriber     savedStoreBrowser
	groupID, subscriberID string
	revoked               atomic.Bool
}

func newManagedSavedReaders(t *testing.T, engine *storage.Engine, d c.Definition, scope string) *managedSavedReaders {
	t.Helper()
	serviceToken := c.NewID()
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/metadata/definitions/"+d.ID ||
			r.Header.Get("X-Tenant-ID") != d.TenantID || r.Header.Get("Authorization") != "Bearer "+serviceToken {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, c.CurrentDefinition{Definition: d, Status: "active", ETag: digest(d)})
	}))
	t.Cleanup(metadata.Close)

	group := c.SessionGroup{ID: c.NewID(), Name: "订阅组"}
	ownerID := c.NewID()
	f := &managedSavedReaders{groupID: group.ID, subscriberID: c.NewID()}
	sessions := map[string]c.Session{}
	checker := savedQueryTestSession(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		if check.SessionFingerprint == "" {
			if session, ok := sessions[check.Token]; ok {
				return session, nil
			}
		} else if check.Method == "GET" && check.Token == "" && check.SessionFingerprint == sessionFingerprint(f.subscriber.token) {
			// Background refresh must resolve the original subscriber's session.
			return sessions[f.subscriber.token], nil
		}
		return c.Session{}, &platform.AccessError{Status: 401}
	})
	auth := authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if p.TenantID != d.TenantID || req.ResourceID != d.ID || (p.Subject != ownerID && p.Subject != f.subscriberID) {
			return c.Decision{}, nil
		}
		dec := c.Decision{Allow: req.Operation == "definition.read" || req.Operation == "instance.query", State: "current", ReadFields: []string{"*"}}
		if p.Subject == f.subscriberID && req.Operation == "instance.query" {
			dec.Allow = !f.revoked.Load()
			dec.RowFilter = &c.Expression{Op: "eq", Field: scope, Value: raw("组内")}
		}
		return dec, nil
	})
	cfg := Config{Engine: engine, MetadataURL: metadata.URL, HTTPClient: metadata.Client(), ServiceToken: serviceToken,
		CursorSecret: c.NewID(), Authorizer: auth, SessionChecker: checker}
	app := platform.ProtectSessionRoutes(serviceToken, false, checker, NewHandler(cfg))
	browser := func(id string) savedStoreBrowser {
		b := savedStoreBrowser{t: t, app: app, token: digest(c.NewID()), csrf: digest(c.NewID())}
		sessions[b.token] = c.Session{
			User:      c.User{ID: id, TenantID: d.TenantID, Enabled: true, SessionGroups: []c.SessionGroup{group}},
			CSRFToken: b.csrf, ExpiresAt: time.Now().Add(time.Hour).Unix(),
		}
		return b
	}
	f.owner, f.subscriber = browser(ownerID), browser(f.subscriberID)
	f.worker = newDataHandler(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_saved_query_snapshots", "af_data_saved_queries", "af_data_saved_query_owners"} {
			stmt := f.worker.platformBind("DELETE FROM " + table + " WHERE tenant_id=?")
			if _, err := engine.DB().ExecContext(ctx, stmt, d.TenantID); err != nil {
				t.Errorf("clean saved read fixture in %s: %T", table, err)
			}
		}
	})
	return f
}

func testManagedSavedReads(t *testing.T, driver string) {
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_READ_TEST_DSN")
	code, state, scope := c.NewID(), c.NewID(), c.NewID()
	d := c.Definition{
		ID: c.NewID(), TenantID: c.NewID(), CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: "事项",
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: code, Name: "编号", DataType: "string", Required: true},
			{ID: state, Name: "状态", DataType: "string", Required: true},
			{ID: scope, Name: "范围", DataType: "string", Required: true},
		}},
	}
	createManagedReadTable(t, engine, d)
	f := newManagedSavedReaders(t, engine, d, scope)
	insert := func(tenant, label, status, visibility string) c.Instance {
		t.Helper()
		id, etag := c.NewID(), c.NewID()
		stmt := "INSERT INTO " + quote(tableName(d.ID)) + " (tenant_id,id,etag," +
			quote(columnName(code)) + "," + quote(columnName(state)) + "," + quote(columnName(scope)) + ") VALUES (?,?,?,?,?,?)"
		if _, err := engine.DB().ExecContext(t.Context(), f.worker.managedReadSQL(stmt), tenant, id, etag, label, status, visibility); err != nil {
			t.Fatalf("insert managed saved read row: %T", err)
		}
		return c.Instance{ID: id, SchemaID: d.ID, ETag: etag, Values: map[string]json.RawMessage{code: raw(label)}}
	}
	first := insert(d.TenantID, "B", "待办", "组内")
	private := insert(d.TenantID, "C", "待办", "个人")
	insert(d.TenantID, "D", "完成", "组内")
	insert(c.NewID(), "E", "待办", "组内")
	checkResult := func(got c.QueryResult, want ...c.Instance) {
		t.Helper()
		if got.HasMore || got.NextCursor != "" || len(got.Fields) != 1 || got.Fields[0].ID != code || !reflect.DeepEqual(got.Data, want) {
			t.Fatal("unexpected saved query projection, row order or access scope")
		}
	}

	saved := f.owner.create(c.SavedQueryInput{
		Name: "按状态查看事项", Source: c.SavedQuerySource{Kind: "visual"},
		Query: c.QuerySpec{
			From: c.Source{SchemaID: d.ID}, Select: []string{code}, Page: c.Page{Limit: 10},
			Where:   &c.Expression{Op: "eq", Field: state, Parameter: "state"},
			OrderBy: []c.Order{{Field: code, Direction: "asc"}},
		},
		Parameters: []c.SavedQueryParameter{{Name: "state", DataType: "string"}},
	})
	path := "/" + saved.ID
	params := map[string]json.RawMessage{"state": raw("待办")}
	execute := c.SavedQueryExecuteRequest{Parameters: params}
	var personal c.QueryResult
	f.owner.check("POST", path+"/execute", "", execute, 200, &personal)
	checkResult(personal, first, private)
	f.subscriber.check("POST", path+"/execute", "", execute, 404, nil)

	f.owner.check("PUT", path+"/sharing", `"`+saved.ETag+`"`, c.SavedQuerySharing{GroupID: f.groupID}, 204, nil)
	shared := f.subscriber.get(saved.ID)
	if !shared.Shared || shared.GroupID != f.groupID || shared.ETag == saved.ETag {
		t.Fatal("expected a shared template with a new ETag")
	}
	snapshot := path + "/snapshot"
	var initial c.SavedQuerySnapshot
	input := c.SavedQuerySnapshotInput{IntervalMinutes: 1, Parameters: params}
	f.subscriber.check("POST", snapshot, `"`+shared.ETag+`"`, input, 201, &initial)
	if initial.ID == "" || initial.Failed || initial.IntervalMinutes != 1 || initial.ResultRevision != 1 || initial.CheckedAt.IsZero() {
		t.Fatal("expected a live subscription with an initial result")
	}
	readSnapshot := func(want ...c.Instance) {
		t.Helper()
		var result c.QueryResult
		f.subscriber.check("GET", snapshot+"/result", "", nil, 200, &result)
		checkResult(result, want...)
	}
	readSnapshot(first)
	f.owner.check("GET", snapshot+"/result", "", nil, 404, nil)

	// Make only this subscription due and run the tenant-scoped worker synchronously.
	refresh := func() {
		t.Helper()
		stmt := f.worker.platformBind("UPDATE af_data_saved_query_snapshots SET due_at=? WHERE " + snapshotKey + " AND config_id=?")
		res, err := engine.DB().ExecContext(t.Context(), stmt, time.Now().UTC().Add(-time.Hour), d.TenantID, f.subscriberID, saved.ID, initial.ID)
		if err != nil {
			t.Fatalf("schedule subscription refresh: %T", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatal("expected exactly one subscription to become due")
		}
		if err := f.worker.refreshSnapshotBatch(t.Context(), d.TenantID); err != nil {
			t.Fatalf("refresh managed subscription: %T", err)
		}
	}
	added := insert(d.TenantID, "A", "待办", "组内")
	var stale c.Error
	f.subscriber.check("GET", snapshot+"/result", "", nil, 409, &stale)
	if stale.Code != "snapshot_stale" {
		t.Fatal("expected stale snapshot before worker refresh")
	}
	refresh()
	var updated c.SavedQuerySnapshot
	f.subscriber.check("GET", snapshot, "", nil, 200, &updated)
	if updated.ID != initial.ID || updated.Failed || updated.ResultRevision != initial.ResultRevision+1 {
		t.Fatal("expected worker to publish the next subscription revision")
	}
	readSnapshot(added, first)

	f.revoked.Store(true)
	var rejection struct {
		Code string          `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	f.subscriber.check("GET", snapshot+"/result", "", nil, 403, &rejection)
	if rejection.Code != "forbidden" || rejection.Data != nil {
		t.Fatal("expected a query permission denial without cached data")
	}
	var denied c.SavedQuerySnapshot
	f.subscriber.check("GET", snapshot, "", nil, 200, &denied)
	if denied.ID != initial.ID || !denied.Failed || denied.ResultRevision != 0 || !denied.CheckedAt.IsZero() {
		t.Fatal("revoked subscriber still has access to result metadata")
	}
	refresh()
	f.subscriber.check("GET", snapshot+"/result", "", nil, 404, nil)
	var remaining *c.SavedQuerySnapshot
	f.subscriber.check("GET", snapshot, "", nil, 200, &remaining)
	if remaining != nil {
		t.Fatal("worker retained a revoked subscription")
	}
	var owned c.QueryResult
	f.owner.check("POST", path+"/execute", "", execute, 200, &owned)
	checkResult(owned, added, first, private)
}
