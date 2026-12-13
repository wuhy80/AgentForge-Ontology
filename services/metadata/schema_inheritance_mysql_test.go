package metadata

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

// Metadata runs against real MySQL; Data acknowledgements are request-bound
// stubs, so this test does not claim concrete inherited-table validation.
func TestMySQLSchemaInheritancePublicationAndFamily(t *testing.T) {
	dsn := os.Getenv("METADATA_TEST_DSN")
	if dsn == "" {
		t.Skip("METADATA_TEST_DSN required for inheritance metadata verification")
	}
	ctx := context.Background()
	engine, err := storage.Open(ctx, storage.Config{Driver: "mysql", DSN: dsn, MaxOpen: 8, MaxIdle: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	if err = storage.Migrate(ctx, engine.DB(), "metadata", Migrations); err != nil {
		t.Fatal(err)
	}
	tenant := "inheritance-" + c.NewID()
	other := "inheritance-other-" + c.NewID()
	defer func() {
		for _, table := range []string{"af_meta_dependencies", "af_meta_outbox", "af_meta_publications", "af_meta_definitions", "af_meta_organizations", "af_meta_tenant_guards"} {
			if _, e := engine.DB().Exec("DELETE FROM "+table+" WHERE tenant_id IN (?,?)", tenant, other); e != nil {
				t.Error(e)
			}
		}
	}()
	serviceKey := strings.Repeat("i", 32)
	dataServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/publications/prepare" || r.URL.Path == "/internal/publications/preview" {
			var input c.PrepareRequest
			if e := json.NewDecoder(r.Body).Decode(&input); e != nil {
				t.Error(e)
			}
			if input.Definition.Schema != nil && input.Definition.Schema.BaseSchemaRef != nil && len(input.Definition.Schema.Properties) < 2 {
				t.Error("Data received unexpanded child definition")
			}
			status := "prepared"
			if strings.HasSuffix(r.URL.Path, "preview") {
				status = "preview"
			}
			writeJSON(w, 200, c.PrepareResult{OperationID: input.OperationID, Status: status})
			return
		}
		if r.URL.Path == "/internal/publications/activate" {
			writeJSON(w, 200, map[string]string{"status": "ready"})
			return
		}
		w.WriteHeader(404)
	}))
	defer dataServer.Close()
	denied := ""
	h := &handler{cfg: Config{Engine: engine, DataURL: dataServer.URL, ServiceToken: serviceKey, Authorizer: authorizerFunc(func(_ context.Context, p c.Principal, request c.AuthorizationRequest) (c.Decision, error) {
		return c.Decision{Allow: !(p.Subject == "restricted" && request.Operation == "definition.read" && request.ResourceID == denied)}, nil
	})}, db: engine.DB(), client: dataServer.Client()}
	app := NewHandler(h.cfg)
	request := func(method, path, scope, etag string, body any) *httptest.ResponseRecorder {
		var payload []byte
		if body != nil {
			payload, _ = json.Marshal(body)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(payload))
		r = r.WithContext(platform.WithPrincipal(r.Context(), c.Principal{Subject: "author", TenantID: scope}))
		if etag != "" {
			r.Header.Set("If-Match", etagHeader(etag))
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		return w
	}
	decode := func(w *httptest.ResponseRecorder, status int, out any) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("HTTP %d want %d: %s", w.Code, status, w.Body)
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	org := func(name string) (c.Organization, c.Organization) {
		var category, group c.Organization
		decode(request("POST", "/metadata/categories", tenant, "", map[string]string{"name": name}), 201, &category)
		decode(request("POST", "/metadata/groups", tenant, "", c.Organization{Name: name, CategoryID: category.ID}), 201, &group)
		return category, group
	}
	baseCat, baseGroup := org("父模型目录")
	childCat, childGroup := org("子模型目录")
	rootField := c.NewID()
	baseInput := c.Definition{Kind: c.KindSchema, CategoryID: baseCat.ID, GroupID: baseGroup.ID, Name: "通用资源", Schema: &c.Schema{Abstract: true, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: rootField, Name: "数量", DataType: "int64", Default: json.RawMessage(`"1"`), Required: true}}, Indexes: []c.Index{{ID: c.NewID(), Name: "数量索引", FieldIDs: []string{rootField}}}}}
	var base c.CurrentDefinition
	decode(request("POST", "/metadata/definitions", tenant, "", baseInput), 201, &base)
	decode(request("POST", "/metadata/definitions/"+base.Definition.ID+"/publish", tenant, base.ETag, nil), 200, nil)
	childField := c.NewID()
	input := c.Definition{Kind: c.KindSchema, CategoryID: childCat.ID, GroupID: childGroup.ID, Name: "具体资源", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: base.Definition.ID}, Properties: []c.Property{{ID: childField, Name: "名称", DataType: "string"}}}}
	var child c.CurrentDefinition
	decode(request("POST", "/metadata/definitions", tenant, "", input), 201, &child)
	if child.Definition.Schema.Abstract || len(child.Definition.Schema.Properties) != 2 || child.Definition.Schema.Properties[0].InheritedFrom != base.Definition.ID || child.Definition.Schema.Properties[0].ID != rootField || child.Definition.Schema.Indexes[0].InheritedFrom != base.Definition.ID {
		t.Fatalf("lost inheritance identity: %+v", child.Definition.Schema)
	}
	family := func(scope string, status int) c.SchemaFamily {
		r := httptest.NewRequest("GET", "/internal/schemas/"+base.Definition.ID+"/family", nil)
		r.Header.Set("Authorization", "Bearer "+serviceKey)
		r.Header.Set("X-Tenant-ID", scope)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		var out c.SchemaFamily
		decode(w, status, &out)
		return out
	}
	if got := family(tenant, 200); len(got.Definitions) != 1 {
		t.Fatal("unpublished child leaked into current family")
	}
	family(other, 404)
	decode(request("GET", "/internal/schemas/"+base.Definition.ID+"/family", tenant, "", nil), 401, nil)
	// Echoing current effective fields is safe, but not changing their contract.
	changed := cloneLinkDefinition(child.Definition)
	changed.Schema.Properties[0].Required = false
	decode(request("PUT", "/metadata/definitions/"+child.Definition.ID+"/draft", tenant, child.ETag, changed), 422, nil)
	changed = cloneLinkDefinition(child.Definition)
	changed.Schema.AncestorIDs = []string{c.NewID()}
	decode(request("PUT", "/metadata/definitions/"+child.Definition.ID+"/draft", tenant, child.ETag, changed), 422, nil)
	// A local formula may reference the inherited stable ID before validation.
	input = cloneLinkDefinition(child.Definition)
	input.Schema.Properties = input.Schema.Properties[1:]
	input.Schema.Properties = append(input.Schema.Properties, c.Property{ID: c.NewID(), Name: "双倍数量", DataType: "decimal", Precision: 24, Scale: 0, Nullable: true, ReadOnly: true, Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add", Args: []c.CalculationField{{FieldID: rootField}, {FieldID: rootField}}}}})
	input.Schema.AncestorIDs = nil
	input.Schema.Indexes = nil
	decode(request("PUT", "/metadata/definitions/"+child.Definition.ID+"/draft", tenant, child.ETag, input), 200, &child)
	decode(request("POST", "/metadata/definitions/"+child.Definition.ID+"/preview", tenant, "", nil), 200, nil)
	decode(request("POST", "/metadata/definitions/"+child.Definition.ID+"/publish", tenant, child.ETag, nil), 200, nil)
	if got := family(tenant, 200); len(got.Definitions) != 2 || got.Definitions[1].Definition.ID != child.Definition.ID {
		t.Fatal("published child missing from family")
	}
	grandchildInput := c.Definition{Kind: c.KindSchema, CategoryID: childCat.ID, GroupID: childGroup.ID, Name: "二级具体资源", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: child.Definition.ID}}}
	var grandchild c.CurrentDefinition
	decode(request("POST", "/metadata/definitions", tenant, "", grandchildInput), 201, &grandchild)
	if len(grandchild.Definition.Schema.Properties) != 3 || len(grandchild.Definition.Schema.AncestorIDs) != 2 || grandchild.Definition.Schema.Properties[0].InheritedFrom != base.Definition.ID || grandchild.Definition.Schema.Properties[1].InheritedFrom != child.Definition.ID {
		t.Fatal("multilevel inheritance lost declaration identities")
	}
	decode(request("POST", "/metadata/definitions/"+grandchild.Definition.ID+"/publish", tenant, grandchild.ETag, nil), 200, nil)
	cycle := cloneLinkDefinition(child.Definition)
	cycle.Schema.BaseSchemaRef = &c.SchemaReference{ID: grandchild.Definition.ID}
	cycle.Schema.AncestorIDs = nil
	decode(request("PUT", "/metadata/definitions/"+child.Definition.ID+"/draft", tenant, child.ETag, cycle), 422, nil)
	var dependent int
	if e := engine.DB().QueryRow("SELECT COUNT(*) FROM af_meta_dependencies WHERE tenant_id=? AND source_id=? AND target_id=?", tenant, child.Definition.ID, base.Definition.ID).Scan(&dependent); e != nil || dependent != 1 {
		t.Fatal("base dependency missing", e)
	}
	// A new base field cannot publish while a child retains old effective fields.
	parentEdit := cloneLinkDefinition(base.Definition)
	parentEdit.Schema.Properties = append(parentEdit.Schema.Properties, c.Property{ID: c.NewID(), Name: "新增字段", DataType: "string"})
	var parentDraft c.CurrentDefinition
	decode(request("PUT", "/metadata/definitions/"+base.Definition.ID+"/draft", tenant, base.ETag, parentEdit), 200, &parentDraft)
	for _, operation := range []string{"preview", "publish"} {
		w := request("POST", "/metadata/definitions/"+base.Definition.ID+"/"+operation, tenant, parentDraft.ETag, nil)
		var failure c.Error
		decode(w, 422, &failure)
		if failure.Code != "inheritance_migration_required" {
			t.Fatalf("missing family migration guard: %+v", failure)
		}
	}
	decode(request("DELETE", "/metadata/definitions/"+base.Definition.ID+"/draft", tenant, parentDraft.ETag, nil), 204, nil)
	if err := h.withTenantTx(ctx, tenant, "", func(tx *sql.Tx) error {
		external := cloneLinkDefinition(base.Definition)
		external.Schema.StorageBinding = &c.StorageBinding{DataSourceID: c.NewID(), Table: "relocated"}
		return guardSchemaInheritanceUpdate(ctx, tx, base.Definition, external)
	}); err == nil {
		t.Fatal("standalone storage relocation ignored descendants")
	}
	// Current and draft base references both participate in dependency checks.
	if err := h.withTenantTx(ctx, tenant, "", func(tx *sql.Tx) error { return checkDefinitionReferences(ctx, tx, tenant, base.Definition.ID) }); err == nil {
		t.Fatal("base lifecycle ignored its child")
	}
	input = cloneLinkDefinition(child.Definition)
	input.ID = ""
	input.TenantID = ""
	input.Name = "跨租户子类"
	input.Schema.Properties = []c.Property{{Name: "本地", DataType: "string"}}
	input.Schema.Indexes = nil
	input.Schema.AncestorIDs = nil
	decode(request("POST", "/metadata/definitions", other, "", input), 422, nil)
	// Base discovery is protected even when the author has edit permission.
	denied = base.Definition.ID
	raw, _ := json.Marshal(input)
	r := httptest.NewRequest("POST", "/metadata/definitions", bytes.NewReader(raw))
	r = r.WithContext(platform.WithPrincipal(r.Context(), c.Principal{Subject: "restricted", TenantID: tenant}))
	w := httptest.NewRecorder()
	app.ServeHTTP(w, r)
	decode(w, 403, nil)
	// The family budget includes saved drafts before they may publish.
	for i := 0; i < c.MaxSchemaFamily-3; i++ {
		item := cloneLinkDefinition(child.Definition)
		item.ID = c.NewID()
		item.Name = "预算草稿" + item.ID
		encoded, _ := json.Marshal(item)
		if _, err := engine.DB().Exec("INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,draft_json,draft_digest,status) VALUES (?,?,?,?,?,?,?,?,?,'draft')", item.ID, tenant, childCat.ID, childGroup.ID, c.KindSchema, item.Name, []byte(item.Name), string(encoded), digestDefinition(item)); err != nil {
			t.Fatal(err)
		}
	}
	input.Name = "超限子类"
	decode(request("POST", "/metadata/definitions", tenant, "", input), 422, nil)
}
