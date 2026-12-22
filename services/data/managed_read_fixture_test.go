package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

// Use only an unused, randomly named table in a disposable platform database.
// The fixture provides a ready gate. Publication is exercised separately.
func createManagedReadTable(t *testing.T, engine *storage.Engine, d c.Definition) {
	t.Helper()
	db, driver := engine.DB(), engine.Capabilities().Driver
	var statements []string
	if driver == "postgresql" {
		spec, err := postgresManagedTable(d)
		if err != nil {
			t.Fatalf("compile PostgreSQL read fixture: %T", err)
		}
		statements = spec.statements()
	} else {
		stmt, err := ddl(d)
		if err != nil {
			t.Fatalf("compile MySQL read fixture: %T", err)
		}
		statements = []string{stmt}
	}
	for i, stmt := range statements {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("create read fixture: %T, state %s", err, postgresErrorCode(err))
		}
		if i == 0 {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if _, err := db.ExecContext(ctx, sourceBind(driver, "DELETE FROM af_data_gates WHERE tenant_id=? AND definition_id=?"), d.TenantID, d.ID); err != nil {
					t.Error("clean up read fixture gate")
				}
				if _, err := db.ExecContext(ctx, managedSQL("DROP TABLE "+quote(tableName(d.ID)), driver == "postgresql")); err != nil {
					t.Error("clean up read fixture table")
				}
			})
		}
	}
	body, err := json.Marshal(d)
	if err != nil {
		t.Fatal("encode read fixture definition")
	}
	const gate = `INSERT INTO af_data_gates(tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature)
 VALUES(?,?,?,'',?,'ready',?,?)`
	if _, err := db.ExecContext(t.Context(), sourceBind(driver, gate), d.TenantID, d.ID, digest(d), c.NewID(), string(body), storageSignature(d)); err != nil {
		t.Fatalf("create read fixture gate: %T", err)
	}
}

type managedReadFixture struct {
	engine   *storage.Engine
	d        c.Definition
	app      http.Handler
	decision atomic.Pointer[c.Decision]
}

func (f *managedReadFixture) setDecision(dec c.Decision) {
	f.decision.Store(&dec)
}

func newManagedReadFixture(t *testing.T, driver string, d c.Definition, dec c.Decision) *managedReadFixture {
	t.Helper()
	f := &managedReadFixture{engine: isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_READ_TEST_DSN"), d: d}
	f.setDecision(dec)
	createManagedReadTable(t, f.engine, d)
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/metadata/definitions/"+d.ID || r.Header.Get("X-Tenant-ID") != d.TenantID {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, c.CurrentDefinition{Definition: d, Status: "active", ETag: digest(d)})
	}))
	t.Cleanup(metadata.Close)
	f.app = NewHandler(Config{Engine: f.engine, MetadataURL: metadata.URL, ServiceToken: c.NewID(), CursorSecret: c.NewID(), Authorizer: authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if p.TenantID != d.TenantID || req.ResourceID != d.ID {
			return c.Decision{}, nil
		}
		return *f.decision.Load(), nil
	})})
	return f
}
func (f *managedReadFixture) call(t *testing.T, method, path string, input any, want int, out any) {
	t.Helper()
	f.request(t, method, path, input, nil, want, out)
}
func (f *managedReadFixture) request(t *testing.T, method, path string, input any, headers map[string]string, want int, out any) http.Header {
	t.Helper()
	var body bytes.Buffer
	if input != nil {
		if err := json.NewEncoder(&body).Encode(input); err != nil {
			t.Fatal("encode read request")
		}
	}
	p := c.Principal{TenantID: f.d.TenantID, Subject: "read-test"}
	ctx := platform.WithPrincipal(t.Context(), p)
	ctx = platform.WithSessionUser(ctx, c.User{TenantID: p.TenantID, ID: p.Subject, Enabled: true})
	r := httptest.NewRequestWithContext(ctx, method, path, &body)
	r.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		r.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	if w.Code != want {
		var e c.Error
		_ = json.Unmarshal(w.Body.Bytes(), &e)
		t.Fatalf("%s response got %d (%s) want %d", method, w.Code, e.Code, want)
	}
	if out != nil && json.Unmarshal(w.Body.Bytes(), out) != nil {
		t.Fatal("decode read response")
	}
	return w.Header()
}
func (f *managedReadFixture) insert(t *testing.T, tenant, id string, fields map[string]any) string {
	t.Helper()
	etag := c.NewID()
	cols := []string{"tenant_id", "id", "etag"}
	args := []any{tenant, id, etag}
	for field, v := range fields {
		cols = append(cols, quote(columnName(field)))
		args = append(args, v)
	}
	stmt := "INSERT INTO " + quote(tableName(f.d.ID)) + " (" + strings.Join(cols, ",") + ") VALUES (" + strings.Repeat("?,", len(args)-1) + "?)"
	if _, err := f.engine.DB().ExecContext(t.Context(), managedSQL(stmt, f.engine.Capabilities().Driver == "postgresql"), args...); err != nil {
		t.Fatalf("insert read fixture: %T, state %s", err, postgresErrorCode(err))
	}
	return etag
}
