package data

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestPostgreSQLRuntimeSearchGuards(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	handler := newDataHandler(Config{Engine: engine, Semantic: &SemanticConfig{Embedding: ModelEndpoint{Model: "fixture"}, Answer: ModelEndpoint{Model: "fixture"}}, Authorizer: authorizerFunc(func(context.Context, c.Principal, c.AuthorizationRequest) (c.Decision, error) {
		t.Fatal("unexpected authorization after platform rejection")
		return c.Decision{}, nil
	})})
	app := handler.routes()
	for _, path := range []string{"/data/semantic-search", "/data/knowledge/ask", "/data/schemas/" + c.NewID() + "/semantic-index/rebuild"} {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("unauthenticated search status %d", w.Code)
		}
		w = httptest.NewRecorder()
		app.ServeHTTP(w, r.WithContext(platform.WithPrincipal(r.Context(), c.Principal{TenantID: c.NewID(), Subject: c.NewID()})))
		if w.Code != 422 || mutationDecode[c.Error](t, w).Code != "search_unavailable" {
			t.Fatalf("unsupported search status %d", w.Code)
		}
	}
	d := testDefinition()
	if err := handler.validateQuerySchema(d); err != nil {
		t.Fatalf("ordinary schema: %v", err)
	}
	d.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "检索", Type: "fulltext", FieldIDs: []string{testFieldCode}}}
	if err := validateSchema(d); err != nil {
		t.Fatalf("invalid test schema: %v", err)
	}
	if err := handler.validateQuerySchema(d); err != nil {
		t.Fatalf("managed fulltext: %v", err)
	}
	for _, path := range []string{"/data/search", "/data/schemas/" + d.ID + "/search-index/rebuild"} {
		w := httptest.NewRecorder()
		app.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		if w.Code != 401 {
			t.Fatalf("unauthenticated managed fulltext status %d", w.Code)
		}
	}
	link := pgDDLTestLink("N:M")
	if err := handler.validateQueryLink(link); err != nil {
		t.Fatal(err)
	}
	link.Link.StorageBinding = &c.LinkStorageBinding{Mode: "junction", DataSourceID: c.NewID(), Table: "edges", SourceColumn: "src", TargetColumn: "dst"}
	if err := handler.validateQueryLink(link); err == nil {
		t.Fatal("exposed mapped Link")
	}
}

func TestPostgreSQLRuntimeFormGate(t *testing.T) {
	f := newPlatformMutationFixture(t, "postgresql")
	for _, want := range []bool{true, false, true} {
		status := "ready"
		if !want {
			status = "prepared"
		}
		if _, err := f.engine.DB().ExecContext(t.Context(), "UPDATE af_data_gates SET status=$1 WHERE tenant_id=$2 AND definition_id=$3", status, f.p.TenantID, f.current.Definition.ID); err != nil {
			t.Fatal(err)
		}
		for _, operation := range []string{"create", "patch"} {
			result := mutationDecode[c.FormDefinition](t, f.call("GET", "/form?operation="+operation, nil, "", 200))
			if result.CreateAllowed != want || result.PatchAllowed != want {
				t.Fatal("form write hints differ from publication gate")
			}
		}
	}
}
