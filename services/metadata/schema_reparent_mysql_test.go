package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLSchemaReparentAuthorityAndOriginalRecovery(t *testing.T) {
	testSchemaReparentAuthorityAndOriginalRecovery(t, "mysql")
}

func TestPostgreSQLSchemaReparentAuthorityAndOriginalRecovery(t *testing.T) {
	testSchemaReparentAuthorityAndOriginalRecovery(t, "postgresql")
}

func testSchemaReparentAuthorityAndOriginalRecovery(t *testing.T, driver string) {
	engine := metadataTestEngine(t, driver)
	db := databaseFor(engine)
	ctx := context.Background()
	tenant, category, group := "reparent-"+c.NewID(), c.NewID(), c.NewID()
	defer func() {
		for _, table := range []string{"af_meta_schema_family_publications", "af_meta_dependencies", "af_meta_outbox", "af_meta_publications", "af_meta_definitions", "af_meta_organizations", "af_meta_tenant_guards"} {
			if _, e := db.Exec("DELETE FROM "+table+" WHERE tenant_id=?", tenant); e != nil {
				t.Errorf("clean up reparent fixtures: %T", e)
			}
		}
	}()
	for _, entry := range []struct{ id, kind, parent, name string }{{category, "category", "", "换父目录"}, {group, "group", category, "换父分组"}} {
		if _, err := db.Exec("INSERT INTO af_meta_organizations (id,tenant_id,kind,parent_id,name,name_key) VALUES (?,?,?,?,?,?)", entry.id, tenant, entry.kind, entry.parent, entry.name, []byte(entry.name)); err != nil {
			t.Fatalf("insert reparent organization: %T", err)
		}
	}
	definition := func(name string, parent *c.Definition) c.Definition {
		d := c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: c.NewID(), Name: name + "字段", DataType: "string", Nullable: true}}}}
		if parent != nil {
			d.Schema.BaseSchemaRef = &c.SchemaReference{ID: parent.ID}
			var err error
			d, err = c.CompileSchemaInheritance(d, parent)
			if err != nil {
				t.Fatalf("compile reparent inheritance: %T", err)
			}
		}
		if err := canonicalDefinition(&d, false); err != nil {
			t.Fatalf("canonicalize reparent definition: %T", err)
		}
		return d
	}
	oldParent := definition("原父", nil)
	oldParent.Schema.DroppedFieldIDs = []string{c.NewID()}
	oldParent.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "原父索引", FieldIDs: []string{oldParent.Schema.Properties[0].ID}}}
	newParent := definition("新父", nil)
	root := definition("移动根", &oldParent)
	child := definition("移动子", &root)
	grand := definition("移动孙", &child)
	insert := func(d c.Definition) {
		raw, _ := json.Marshal(d)
		if _, e := db.Exec("INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,current_json,current_digest,status) VALUES (?,?,?,?,?,?,?,?,?,'active')", d.ID, tenant, category, group, d.Kind, d.Name, []byte(d.Name), string(raw), digestDefinition(d)); e != nil {
			t.Fatalf("insert reparent definition: %T", e)
		}
	}
	for _, d := range []c.Definition{oldParent, newParent, root, child, grand} {
		insert(d)
	}
	var mu sync.Mutex
	deny, mode := "", ""
	var received c.SchemaFamilyMigration
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var m c.SchemaFamilyMigration
		if json.NewDecoder(r.Body).Decode(&m) != nil || c.ValidateSchemaFamilyMigration(m) != nil {
			t.Error("Data received an unproven reparent manifest")
			w.WriteHeader(422)
			return
		}
		received = m
		status := "preview"
		if strings.HasSuffix(r.URL.Path, "/prepare") {
			status = "prepared"
		} else if strings.HasSuffix(r.URL.Path, "/activate") {
			status = "ready"
		}
		out := c.SchemaFamilyMigrationResult{OperationID: m.OperationID, Status: status}
		for _, item := range m.Members {
			out.Members = append(out.Members, c.SchemaFamilyMemberResult{DefinitionID: item.Definition.ID, PreviousETag: item.Previous.ETag, ETag: item.Digest, Status: status})
		}
		if mode == "missing" && status == "prepared" {
			out.Members = out.Members[:len(out.Members)-1]
		}
		writeJSON(w, 200, out)
	}))
	defer stub.Close()
	app := NewHandler(Config{Engine: engine, ServiceToken: strings.Repeat("r", 32), DataURL: stub.URL, HTTPClient: stub.Client(), Authorizer: authorizerFunc(func(_ context.Context, _ c.Principal, request c.AuthorizationRequest) (c.Decision, error) {
		mu.Lock()
		defer mu.Unlock()
		return c.Decision{Allow: request.ResourceID != deny, ReadFields: []string{"*"}, WriteFields: []string{"*"}}, nil
	})})
	request := func(method, path, etag string, input any, status int, out any) {
		t.Helper()
		var body []byte
		if input != nil {
			body, _ = json.Marshal(input)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r = r.WithContext(platform.WithPrincipal(ctx, c.Principal{TenantID: tenant, Subject: "author"}))
		if etag != "" {
			r.Header.Set("If-Match", etagHeader(etag))
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("HTTP %d want %d", w.Code, status)
		}
		if out != nil && json.Unmarshal(w.Body.Bytes(), out) != nil {
			t.Fatal("invalid reparent response")
		}
	}
	current := func(id string) c.CurrentDefinition {
		t.Helper()
		var out c.CurrentDefinition
		request("GET", "/metadata/definitions/"+id, "", nil, 200, &out)
		return out
	}
	input := c.LocalSchemaDeclarations(root)
	input.Schema.BaseSchemaRef = &c.SchemaReference{ID: newParent.ID}
	path := "/metadata/definitions/" + root.ID
	mu.Lock()
	deny = newParent.ID
	mu.Unlock()
	request("PUT", path+"/draft", digestDefinition(root), input, 403, nil)
	mu.Lock()
	deny = ""
	mu.Unlock()
	var draft c.CurrentDefinition
	request("PUT", path+"/draft", digestDefinition(root), input, 200, &draft)
	if len(draft.Definition.Schema.RetainedDeclarations) != 3 {
		t.Fatal("save lost old field/index/permanent marker")
	}
	request("POST", path+"/publish", draft.ETag, nil, 422, nil)
	cycle := c.LocalSchemaDeclarations(root)
	cycle.Schema.BaseSchemaRef = &c.SchemaReference{ID: grand.ID}
	request("PUT", path+"/draft", draft.ETag, cycle, 422, nil)
	mu.Lock()
	deny = oldParent.ID
	mu.Unlock()
	request("POST", path+"/family-preview", draft.ETag, nil, 403, nil)
	mu.Lock()
	deny = ""
	mu.Unlock()
	parentRaw, _ := json.Marshal(newParent)
	if _, err := db.Exec("UPDATE af_meta_definitions SET draft_json=?,draft_digest=? WHERE tenant_id=? AND id=?", string(parentRaw), digestDefinition(newParent), tenant, newParent.ID); err != nil {
		t.Fatalf("set parent draft: %T", err)
	}
	request("POST", path+"/family-preview", draft.ETag, nil, 409, nil)
	if _, err := db.Exec("UPDATE af_meta_definitions SET draft_json=NULL,draft_digest='' WHERE tenant_id=? AND id=?", tenant, newParent.ID); err != nil {
		t.Fatalf("clear parent draft: %T", err)
	}
	var budgetMembers []string
	for i := 0; i < 29; i++ {
		other := definition(fmt.Sprintf("目标族成员%d", i), &newParent)
		insert(other)
		budgetMembers = append(budgetMembers, other.ID)
	}
	request("POST", path+"/family-preview", draft.ETag, nil, 422, nil)
	for _, id := range budgetMembers {
		if _, err := db.Exec("DELETE FROM af_meta_definitions WHERE tenant_id=? AND id=?", tenant, id); err != nil {
			t.Fatalf("delete budget member: %T", err)
		}
	}
	grandRaw, _ := json.Marshal(grand)
	if _, err := db.Exec("UPDATE af_meta_definitions SET draft_json=?,draft_digest=? WHERE tenant_id=? AND id=?", string(grandRaw), digestDefinition(grand), tenant, grand.ID); err != nil {
		t.Fatalf("set grandchild draft: %T", err)
	}
	request("POST", path+"/family-preview", draft.ETag, nil, 409, nil)
	if _, err := db.Exec("UPDATE af_meta_definitions SET draft_json=NULL,draft_digest='' WHERE tenant_id=? AND id=?", tenant, grand.ID); err != nil {
		t.Fatalf("clear grandchild draft: %T", err)
	}
	var plan c.SchemaFamilyPreview
	request("POST", path+"/family-preview", draft.ETag, nil, 200, &plan)
	if plan.ChangeKind != c.SchemaFamilyReparentV1 || len(plan.Members) != 3 || len(plan.Ancestors) != 2 {
		t.Fatal("wrong reparent preview range")
	}
	changedParent := cloneLinkDefinition(newParent)
	changedParent.Name = "新父改名"
	changedRaw, _ := json.Marshal(changedParent)
	if _, err := db.Exec("UPDATE af_meta_definitions SET current_json=?,current_digest=? WHERE tenant_id=? AND id=?", string(changedRaw), digestDefinition(changedParent), tenant, newParent.ID); err != nil {
		t.Fatalf("update parent definition: %T", err)
	}
	request("POST", path+"/family-publish", draft.ETag, c.SchemaFamilyPublishRequest{PlanETag: plan.ETag}, 409, nil)
	request("POST", path+"/family-preview", draft.ETag, nil, 200, &plan)
	mu.Lock()
	mode = "missing"
	mu.Unlock()
	var failure struct {
		Publication c.SchemaFamilyPublication `json:"publication"`
	}
	request("POST", path+"/family-publish", draft.ETag, c.SchemaFamilyPublishRequest{PlanETag: plan.ETag}, 503, &failure)
	if failure.Publication.ID == "" || len(received.Context) != 2 {
		t.Fatal("new/old ancestor evidence or recovery identity missing")
	}
	mu.Lock()
	mode, deny = "", oldParent.ID
	mu.Unlock()
	resume := "/metadata/schema-family-publications/" + failure.Publication.ID + "/resume"
	var denied struct {
		Publication c.SchemaFamilyPublication `json:"publication"`
	}
	request("POST", resume, plan.ETag, nil, 403, &denied)
	if len(denied.Publication.Members) != 0 || len(denied.Publication.Ancestors) != 0 || denied.Publication.ID != failure.Publication.ID {
		t.Fatal("revocation leaked ancestor details or lost recovery identity")
	}
	mu.Lock()
	deny = ""
	mu.Unlock()
	restoreAudit := failDefinitionAudit(t, db, tenant, grand.ID, "")
	request("POST", resume, plan.ETag, nil, 503, nil)
	for _, original := range []c.Definition{root, child, grand} {
		if current(original.ID).ETag != digestDefinition(original) {
			t.Fatal("audit failure partially switched a moving subtree")
		}
	}
	restoreAudit()
	request("POST", resume, plan.ETag, nil, 200, nil)
	request("POST", resume, plan.ETag, nil, 200, nil)
	for _, id := range []string{root.ID, child.ID, grand.ID} {
		got := current(id)
		for _, mark := range got.Definition.Schema.RetainedDeclarations {
			if mark.RetainedBy != root.ID || mark.DeclaredBy != oldParent.ID {
				t.Fatal("retained provenance was rewritten")
			}
		}
	}
	got := current(root.ID)
	normal := c.LocalSchemaDeclarations(got.Definition)
	normal.Schema.RetainedDeclarations = nil
	var local []c.Property
	for _, p := range normal.Schema.Properties {
		if p.InheritedFrom == "" {
			local = append(local, p)
		}
	}
	normal.Schema.Properties, normal.Schema.Indexes = local, nil
	request("PUT", path+"/draft", got.ETag, normal, 200, &draft)
	if draft.ETag != got.ETag {
		t.Fatal("omitting own retained declarations changed current identity")
	}
	forged := cloneLinkDefinition(draft.Definition)
	forged.Schema.RetainedDeclarations[0].DeclaredBy = c.NewID()
	request("PUT", path+"/draft", draft.ETag, forged, 422, nil)
}
