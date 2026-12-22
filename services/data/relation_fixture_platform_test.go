package data

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Exercise the actual query handler over physical tables. Only metadata and
// authorization are simulated. Direct fixture writes do not use Link APIs.
type managedRelationFixture struct {
	*managedReadFixture
	left, right, edge c.Definition
	mu                sync.RWMutex
	grants            map[[2]string]c.Decision
}

func newManagedRelationFixture(t *testing.T, driver string, configure func(*c.Link)) *managedRelationFixture {
	t.Helper()
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_RELATION_TEST_DSN")
	f := &managedRelationFixture{managedReadFixture: &managedReadFixture{engine: engine}, left: testDefinition(), right: testDefinition(), edge: pgDDLTestLink("N:M"), grants: map[[2]string]c.Decision{}}
	f.left.ID, f.right.ID = c.NewID(), c.NewID()
	f.right.Name = "目标"
	f.left.TenantID, f.left.CategoryID, f.left.GroupID = c.NewID(), c.NewID(), c.NewID()
	for _, def := range []*c.Definition{&f.edge, &f.right} {
		def.TenantID, def.CategoryID, def.GroupID = f.left.TenantID, f.left.CategoryID, f.left.GroupID
	}
	f.d = f.left
	f.edge.Name = "测试关联"
	f.edge.Link.SourceSchemaID, f.edge.Link.TargetSchemaID = f.left.ID, f.right.ID
	f.edge.Link.ForwardName, f.edge.Link.ReverseName = "到目标", "回到设备"
	if configure != nil {
		configure(f.edge.Link)
	}
	createManagedReadTable(t, engine, f.left)
	createManagedReadTable(t, engine, f.right)
	f.createLink(t, f.edge)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stmt := "DELETE FROM af_data_outbox WHERE tenant_id=? AND schema_id=?"
		if _, err := engine.DB().ExecContext(ctx, managedSQL(stmt, driver == "postgresql"), f.edge.TenantID, f.edge.ID); err != nil {
			t.Error("clean up link events")
		}
	})
	definitions := map[string]c.Definition{f.left.ID: f.left, f.right.ID: f.right, f.edge.ID: f.edge}
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d, ok := definitions[strings.TrimPrefix(r.URL.Path, "/metadata/definitions/")]
		if !ok || r.Method != "GET" || r.Header.Get("X-Tenant-ID") != d.TenantID {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, c.CurrentDefinition{Definition: d, Status: "active", ETag: digest(d)})
	}))
	t.Cleanup(meta.Close)
	f.app = NewHandler(Config{Engine: engine, MetadataURL: meta.URL, ServiceToken: c.NewID(), CursorSecret: c.NewID(), Authorizer: authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if _, ok := definitions[req.ResourceID]; !ok || p.TenantID != f.left.TenantID || p.Subject != "read-test" {
			return c.Decision{}, nil
		}
		f.mu.RLock()
		defer f.mu.RUnlock()
		if grant, ok := f.grants[[2]string{req.Operation, req.ResourceID}]; ok {
			return grant, nil
		}
		return c.Decision{Allow: true, ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: "initial"}, nil
	})})
	return f
}

func (f *managedRelationFixture) createLink(t *testing.T, d c.Definition) {
	t.Helper()
	db, postgres := f.engine.DB(), f.engine.Capabilities().Driver == "postgresql"
	var ddl []string
	if postgres {
		table, err := postgresManagedTable(d)
		if err != nil {
			t.Fatalf("compile link: %T", err)
		}
		ddl = table.statements()
	} else {
		stmt, err := linkDDL(d)
		if err != nil {
			t.Fatalf("compile link: %T", err)
		}
		ddl = []string{stmt}
	}
	for i, stmt := range ddl {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("create link: %T", err)
		}
		if i == 0 {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if _, err := db.ExecContext(ctx, managedSQL("DELETE FROM af_data_gates WHERE tenant_id=? AND definition_id=?", postgres), d.TenantID, d.ID); err != nil {
					t.Error("link gate cleanup")
				}
				if _, err := db.ExecContext(ctx, managedSQL("DROP TABLE "+quote(linkTableName(d.ID)), postgres)); err != nil {
					t.Error("link cleanup")
				}
			})
		}
	}
	const gate = "INSERT INTO af_data_gates(tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature) VALUES(?,?,?,'',?,'ready',?,?)"
	if _, err := db.ExecContext(t.Context(), managedSQL(gate, postgres), d.TenantID, d.ID, digest(d), c.NewID(), string(mustMutationJSON(t, d)), linkStorageSignature(d)); err != nil {
		t.Fatalf("insert Link gate: %T", err)
	}
}

func (f *managedRelationFixture) set(t *testing.T, op, resourceID string, decision c.Decision) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grants[[2]string{op, resourceID}] = decision
}
func (f *managedRelationFixture) add(t *testing.T, model c.Definition, id, code, dept string, price any) {
	t.Helper()
	fixture := managedReadFixture{engine: f.engine, d: model}
	fixture.insert(t, model.TenantID, id, map[string]any{testFieldCode: code, testFieldDept: dept, testFieldPrice: price})
}
func (f *managedRelationFixture) connect(t *testing.T, edge c.LinkInstance) string {
	t.Helper()
	if edge.ID == "" {
		edge.ID = c.NewID()
	}
	if edge.ETag == "" {
		edge.ETag = c.NewID()
	}
	cols := "tenant_id,id,source_id,target_id,etag"
	args := []any{f.left.TenantID, edge.ID, edge.SourceID, edge.TargetID, edge.ETag}
	if edge.ValidFrom != "" {
		cols += ",valid_from,valid_to"
		args = append(args, temporalSQLTime(edge.ValidFrom), temporalSQLEnd(edge.ValidTo))
	}
	if edge.ContextID != "" {
		cols += ",context_id"
		args = append(args, edge.ContextID)
	}
	if len(edge.Values) > 0 {
		cols += ",edge_values"
		data, err := json.Marshal(edge.Values)
		if err != nil {
			t.Fatal("encode link values")
		}
		args = append(args, string(data))
	}
	insert := "INSERT INTO " + quote(linkTableName(f.edge.ID)) + " (" + cols + ") VALUES (" + strings.Repeat("?,", len(args)-1) + "?)"
	if _, err := f.engine.DB().ExecContext(t.Context(), managedSQL(insert, f.engine.Capabilities().Driver == "postgresql"), args...); err != nil {
		t.Fatalf("insert link: %T state %s", err, postgresErrorCode(err))
	}
	return edge.ID
}
func (f *managedRelationFixture) query(t *testing.T, q c.QuerySpec, status int) c.QueryResult {
	t.Helper()
	var out c.QueryResult
	f.call(t, "POST", "/data/query", q, status, &out)
	return out
}

func (f *managedRelationFixture) events(t *testing.T, event string) int {
	t.Helper()
	stmt := "SELECT COUNT(*) FROM af_data_outbox WHERE tenant_id=? AND schema_id=?"
	args := []any{f.edge.TenantID, f.edge.ID}
	if event != "" {
		stmt += " AND event_type=?"
		args = append(args, event)
	}
	var count int
	if err := f.engine.DB().QueryRowContext(t.Context(), managedSQL(stmt, f.engine.Capabilities().Driver == "postgresql"), args...).Scan(&count); err != nil {
		t.Fatalf("count link events: %T", err)
	}
	return count
}
