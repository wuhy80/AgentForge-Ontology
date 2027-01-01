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
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

func TestMySQLSchemaFamilyPublication(t *testing.T) {
	testSchemaFamilyPublication(t, "mysql")
}

func TestPostgreSQLSchemaFamilyPublication(t *testing.T) {
	testSchemaFamilyPublication(t, "postgresql")
}

// Metadata uses real transactions and request-bound Data acknowledgements.
// Concrete table DDL is tested separately by Data/integration.
func testSchemaFamilyPublication(t *testing.T, driver string) {
	engine := metadataTestEngine(t, driver)
	db := databaseFor(engine)
	tenant := "family-" + c.NewID()
	defer func() {
		for _, table := range []string{"af_meta_schema_family_publications", "af_meta_dependencies", "af_meta_outbox", "af_meta_publications", "af_meta_definitions", "af_meta_organizations", "af_meta_tenant_guards", "af_identity_sessions", "af_identity_audit", "af_identity_roles", "af_identity_users", "af_identity_tenants"} {
			if _, e := db.Exec("DELETE FROM "+table+" WHERE tenant_id=?", tenant); e != nil {
				t.Errorf("clean up family fixtures: %T", e)
			}
		}
	}()
	category, group := c.NewID(), c.NewID()
	category2, group2 := c.NewID(), c.NewID()
	for _, entry := range []struct{ id, kind, parent, name string }{{category, "category", "", "根目录"}, {group, "group", category, "根分组"}, {category2, "category", "", "派生目录"}, {group2, "group", category2, "派生分组"}} {
		if _, err := db.Exec("INSERT INTO af_meta_organizations (id,tenant_id,kind,parent_id,name,name_key) VALUES (?,?,?,?,?,?)", entry.id, tenant, entry.kind, entry.parent, entry.name, []byte(entry.name)); err != nil {
			t.Fatalf("insert family organization: %T", err)
		}
	}
	rootID, childID, grandID := "10"+c.NewID()[2:], "20"+c.NewID()[2:], "30"+c.NewID()[2:]
	root := c.Definition{ID: rootID, TenantID: tenant, CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: "抽象基类", Schema: &c.Schema{Abstract: true, Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: c.NewID(), Name: "公共字段", DataType: "string", Nullable: true}}}}
	left, right, third, computed, indexID := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	for i, id := range []string{left, right, third} {
		root.Schema.Properties = append(root.Schema.Properties, c.Property{ID: id, Name: fmt.Sprintf("数值%d", i+1), DataType: "int64", Nullable: true})
	}
	root.Schema.Properties = append(root.Schema.Properties, c.Property{ID: computed, Name: "计算合计", DataType: "decimal", Precision: 22, Scale: 0, Nullable: true, ReadOnly: true, Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add", Args: []c.CalculationField{{FieldID: left}, {FieldID: right}}}}})
	root.Schema.Indexes = []c.Index{{ID: indexID, Name: "公共字段索引", FieldIDs: []string{root.Schema.Properties[0].ID}}}
	child := c.Definition{ID: childID, TenantID: tenant, CategoryID: category2, GroupID: group2, Kind: c.KindSchema, Name: "保密后代", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: root.ID}, Properties: []c.Property{{ID: c.NewID(), Name: "子类字段", DataType: "string", Nullable: true}}}}
	child, err := c.CompileSchemaInheritance(child, &root)
	if err != nil {
		t.Fatalf("compile child inheritance: %T", err)
	}
	grand := c.Definition{ID: grandID, TenantID: tenant, CategoryID: category2, GroupID: group2, Kind: c.KindSchema, Name: "孙类", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: child.ID}, Properties: []c.Property{{ID: c.NewID(), Name: "孙类字段", DataType: "string", Nullable: true}}}}
	grand, err = c.CompileSchemaInheritance(grand, &child)
	if err != nil {
		t.Fatalf("compile grandchild inheritance: %T", err)
	}
	for _, d := range []c.Definition{root, child, grand} {
		raw, _ := json.Marshal(d)
		if _, err := db.Exec("INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,current_json,current_digest,status) VALUES (?,?,?,?,?,?,?,?,?,'active')", d.ID, tenant, d.CategoryID, d.GroupID, d.Kind, d.Name, []byte(d.Name), string(raw), digestDefinition(d)); err != nil {
			t.Fatalf("insert family definition: %T", err)
		}
	}
	dataMode, denySubject, hiddenReference, denyPatch, filterPatch, denyRead, filterRead := "", "", "", "", "", "", ""
	prepareCalls, activateCalls := 0, 0
	var received []c.SchemaFamilyMigration
	var stateMu sync.Mutex
	setMode := func(mode string) { stateMu.Lock(); defer stateMu.Unlock(); dataMode = mode }
	setDeny := func(subject string) { stateMu.Lock(); defer stateMu.Unlock(); denySubject = subject }
	counts := func() (int, int) { stateMu.Lock(); defer stateMu.Unlock(); return prepareCalls, activateCalls }
	lastReceived := func() c.SchemaFamilyMigration {
		stateMu.Lock()
		defer stateMu.Unlock()
		return received[len(received)-1]
	}
	data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stateMu.Lock()
		defer stateMu.Unlock()
		if r.Header.Get("X-Tenant-ID") != tenant || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("f", 32) {
			t.Error("missing service identity")
		}
		if r.URL.Path == "/internal/publications/prepare" {
			var input c.PrepareRequest
			_ = json.NewDecoder(r.Body).Decode(&input)
			writeJSON(w, 200, c.PrepareResult{OperationID: input.OperationID, Status: "prepared"})
			return
		}
		if r.URL.Path == "/internal/publications/activate" {
			writeJSON(w, 200, map[string]string{"status": "ready"})
			return
		}
		var m c.SchemaFamilyMigration
		if e := json.NewDecoder(r.Body).Decode(&m); e != nil {
			t.Errorf("decode submitted manifest: %T", e)
		}
		if e := c.ValidateSchemaFamilyMigration(m); e != nil {
			t.Errorf("invalid submitted manifest: %T", e)
		}
		status := "preview"
		switch r.URL.Path {
		case "/internal/schema-families/preview":
		case "/internal/schema-families/prepare":
			prepareCalls++
			received = append(received, m)
			status = "prepared"
			if dataMode == "reject" {
				writeJSON(w, 422, c.Error{Code: "schema_family_rejected", Message: "preflight only"})
				return
			}
			if dataMode == "revoke" {
				denySubject = "author"
			}
		case "/internal/schema-families/activate":
			activateCalls++
			status = "ready"
			if dataMode == "activation" {
				w.WriteHeader(503)
				return
			}
		default:
			t.Error("unexpected Data request path")
			w.WriteHeader(404)
			return
		}
		out := c.SchemaFamilyMigrationResult{OperationID: m.OperationID, Status: status}
		for _, item := range m.Members {
			statements := []string{"ALTER TABLE <managed> ADD COLUMN <field>"}
			if m.ChangeKind == c.SchemaFamilyMetadataV1 || m.ChangeKind == c.SchemaFamilyRetirementV1 {
				statements = []string{}
			}
			out.Members = append(out.Members, c.SchemaFamilyMemberResult{DefinitionID: item.Definition.ID, Name: "untrusted name", PreviousETag: item.Previous.ETag, ETag: item.Digest, Status: status, Statements: statements})
		}
		if dataMode == "missing" && status == "prepared" {
			out.Members = out.Members[:len(out.Members)-1]
		}
		writeJSON(w, 200, out)
	}))
	defer data.Close()
	app := NewHandler(Config{Engine: engine, ServiceToken: strings.Repeat("f", 32), DataURL: data.URL, HTTPClient: data.Client(), CallablePolicyReferences: identity.NewDatabaseStore(engine, nil, ""), Authorizer: authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		stateMu.Lock()
		defer stateMu.Unlock()
		denied := p.Subject == denySubject && req.ResourceID == childID && req.Operation == "definition.edit" || req.ResourceID == hiddenReference && (req.Operation == "definition.read" || req.Operation == "definition.edit")
		decision := c.Decision{Allow: !denied, ReadFields: []string{"*"}, WriteFields: []string{"*"}}
		if req.Operation == "instance.patch" && req.ResourceID == denyPatch {
			decision.Allow = false
		}
		if req.Operation == "instance.patch" && req.ResourceID == filterPatch {
			decision.RowFilter = &c.Expression{Op: "eq", Field: "restricted"}
		}
		if req.Operation == "instance.read" && req.ResourceID == denyRead {
			decision.ReadFields = nil
		}
		if req.Operation == "instance.read" && req.ResourceID == filterRead {
			decision.RowFilter = &c.Expression{Op: "eq", Field: "restricted"}
		}
		return decision, nil
	})})
	requestAs := func(subject, scope, method, path, etag string, input any) *httptest.ResponseRecorder {
		var body []byte
		if input != nil {
			body, _ = json.Marshal(input)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r = r.WithContext(platform.WithPrincipal(r.Context(), c.Principal{TenantID: scope, Subject: subject}))
		if etag != "" {
			r.Header.Set("If-Match", etagHeader(etag))
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		return w
	}
	request := func(method, path, etag string, input any) *httptest.ResponseRecorder {
		return requestAs("author", tenant, method, path, etag, input)
	}
	check := func(w *httptest.ResponseRecorder, status int, out any) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("HTTP %d want %d", w.Code, status)
		}
		if out != nil {
			if e := json.Unmarshal(w.Body.Bytes(), out); e != nil {
				t.Fatalf("decode family response: %T", e)
			}
		}
	}
	current := func(id string) c.CurrentDefinition {
		t.Helper()
		var out c.CurrentDefinition
		check(request("GET", "/metadata/definitions/"+id, "", nil), 200, &out)
		return out
	}
	addDraft := func(name string) c.CurrentDefinition {
		t.Helper()
		old := current(rootID)
		d := old.Definition
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: c.NewID(), Name: name, DataType: "string", Nullable: true})
		var out c.CurrentDefinition
		check(request("PUT", "/metadata/definitions/"+rootID+"/draft", old.ETag, d), 200, &out)
		return out
	}
	preview := func(draft c.CurrentDefinition) c.SchemaFamilyPreview {
		t.Helper()
		var out c.SchemaFamilyPreview
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 200, &out)
		if len(out.Members) != 3 || out.Members[1].Name != "保密后代" {
			t.Fatal("incomplete preview")
		}
		return out
	}
	publish := func(draft c.CurrentDefinition, plan c.SchemaFamilyPreview) *httptest.ResponseRecorder {
		return request("POST", "/metadata/definitions/"+rootID+"/family-publish", draft.ETag, c.SchemaFamilyPublishRequest{PlanETag: plan.ETag})
	}
	lookup := func(plan c.SchemaFamilyPreview) string {
		return "/metadata/definitions/" + rootID + "/family-publication?planETag=" + plan.ETag
	}
	guard := func() string {
		var active string
		if e := db.QueryRow("SELECT publication_id FROM af_meta_tenant_guards WHERE tenant_id=?", tenant).Scan(&active); e != nil {
			t.Fatalf("read publication guard: %T", e)
		}
		return active
	}
	publication := func(w *httptest.ResponseRecorder) c.SchemaFamilyPublication {
		var out struct {
			Publication c.SchemaFamilyPublication `json:"publication"`
		}
		if e := json.Unmarshal(w.Body.Bytes(), &out); e != nil {
			t.Fatalf("decode publication: %T", e)
		}
		return out.Publication
	}

	t.Run("preview and whole-family commit", func(t *testing.T) {
		draft := addDraft("追加一")
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", "", nil), 428, nil)
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", strings.Repeat("a", 64), nil), 412, nil)
		plan := preview(draft)
		check(request("GET", lookup(plan), "", nil), 404, nil)
		for _, suffix := range []string{"&planETag=" + plan.ETag, "&extra=1", "0", "&bad=%xx"} {
			check(request("GET", lookup(plan)+suffix, "", nil), 400, nil)
		}
		check(request("GET", lookup(plan), "", map[string]string{"unexpected": "body"}), 400, nil)
		prepares, _ := counts()
		if plan.ETag != preview(draft).ETag || prepares != 0 || guard() != "" {
			t.Fatal("preview changed state or nondeterministic plan")
		}
		var out c.SchemaFamilyPublication
		check(publish(draft, plan), 200, &out)
		var found c.SchemaFamilyPublication
		response := request("GET", lookup(plan), "", nil)
		check(response, 200, &found)
		if familyHash(found) != familyHash(out) || response.Header().Get("ETag") != etagHeader(plan.ETag) {
			t.Fatal("lookup must return the same publication and approved plan")
		}
		check(requestAs("author", "another-tenant", "GET", lookup(plan), "", nil), 404, nil)
		check(request("GET", strings.Replace(lookup(plan), rootID, childID, 1), "", nil), 404, nil)
		setDeny("author")
		denied := request("GET", lookup(plan), "", nil)
		setDeny("")
		check(denied, 403, nil)
		if strings.Contains(denied.Body.String(), childID) || strings.Contains(denied.Body.String(), out.ID) {
			t.Fatal("publication lookup exposed an unauthorized family")
		}
		prepares, activations := counts()
		if out.Status != "succeeded" || guard() != "" || prepares != 1 || activations != 1 {
			t.Fatal("bad completion")
		}
		for _, id := range []string{rootID, childID, grandID} {
			got := current(id)
			found := false
			for _, field := range got.Definition.Schema.Properties {
				if field.Name == "追加一" {
					found = true
					if id != rootID && field.InheritedFrom != rootID {
						t.Fatal("lost original declaring identity")
					}
				}
			}
			if !found {
				t.Fatal("member did not switch")
			}
		}
		check(publish(draft, plan), 200, nil)
		prepares, activations = counts()
		if prepares != 1 || activations != 1 {
			t.Fatal("completed replay ran Data again")
		}
		var events int
		if e := db.QueryRow("SELECT COUNT(*) FROM af_meta_outbox WHERE tenant_id=? AND (id=? OR event_type='definition.activated')", tenant, out.ID).Scan(&events); e != nil || events != 4 {
			t.Fatalf("duplicate or missing family audit: %d (query error: %T)", events, e)
		}
		check(requestAs("author", "another-tenant", "GET", "/metadata/schema-family-publications/"+out.ID, "", nil), 404, nil)
	})

	t.Run("hidden draft disabled and stale context", func(t *testing.T) {
		draft := addDraft("追加二")
		setDeny("author")
		w := request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil)
		check(w, 403, nil)
		if strings.Contains(w.Body.String(), childID) || strings.Contains(w.Body.String(), "保密后代") {
			t.Fatal("hidden member leaked")
		}
		setDeny("")
		if _, e := db.Exec("UPDATE af_meta_definitions SET draft_json=current_json,draft_digest=current_digest WHERE tenant_id=? AND id=?", tenant, childID); e != nil {
			t.Fatalf("set child draft: %T", e)
		}
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 409, nil)
		if _, e := db.Exec("UPDATE af_meta_definitions SET draft_json=NULL,draft_digest='',status='disabled' WHERE tenant_id=? AND id=?", tenant, childID); e != nil {
			t.Fatalf("disable child: %T", e)
		}
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 409, nil)
		if _, e := db.Exec("UPDATE af_meta_definitions SET status='active' WHERE tenant_id=? AND id=?", tenant, childID); e != nil {
			t.Fatalf("enable child: %T", e)
		}
		plan := preview(draft)
		altered := current(childID).Definition
		altered.Description = "external current changed"
		raw, _ := json.Marshal(altered)
		if _, e := db.Exec("UPDATE af_meta_definitions SET current_json=?,current_digest=? WHERE tenant_id=? AND id=?", string(raw), digestDefinition(altered), tenant, childID); e != nil {
			t.Fatalf("change child definition: %T", e)
		}
		check(publish(draft, plan), 409, nil)
		check(publish(draft, preview(draft)), 200, nil)
	})

	t.Run("audit failure rolls back every member", func(t *testing.T) {
		draft, oldChild, oldGrand := addDraft("追加三"), current(childID), current(grandID)
		oldRoot := current(rootID)
		plan := preview(draft)
		restoreAudit := failDefinitionAudit(t, db, tenant, grandID, "definition.activated")
		w := publish(draft, plan)
		check(w, 503, nil)
		out := publication(w)
		if out.ID == "" || guard() != out.ID {
			t.Fatal("failure lost persistent intent")
		}
		for _, old := range []c.CurrentDefinition{oldRoot, oldChild, oldGrand} {
			if current(old.Definition.ID).ETag != old.ETag {
				t.Fatal("partially committed family")
			}
		}
		check(request("POST", "/metadata/definitions/"+rootID+"/publish", draft.ETag, nil), 409, nil)
		restoreAudit()
		check(request("POST", "/metadata/schema-family-publications/"+out.ID+"/resume", plan.ETag, nil), 200, nil)
		if guard() != "" {
			t.Fatal("recovery did not release guard")
		}
	})

	t.Run("activation acknowledgement loss", func(t *testing.T) {
		draft := addDraft("追加四")
		plan := preview(draft)
		setMode("activation")
		w := publish(draft, plan)
		check(w, 503, nil)
		out := publication(w)
		if out.Status != "activation_pending" || current(rootID).ETag != draft.ETag || guard() != out.ID {
			t.Fatal("commit and activation phases not separated")
		}
		before, _ := counts()
		setMode("")
		check(request("POST", "/metadata/schema-family-publications/"+out.ID+"/resume", plan.ETag, nil), 200, nil)
		after, _ := counts()
		if after != before || guard() != "" {
			t.Fatal("activation retry prepared data again")
		}
	})

	t.Run("incomplete receipt keeps original manifest", func(t *testing.T) {
		draft := addDraft("追加五")
		plan := preview(draft)
		setMode("missing")
		w := publish(draft, plan)
		check(w, 503, nil)
		out := publication(w)
		if out.Status != "prepare_failed" || guard() != out.ID {
			t.Fatal("incomplete receipt incorrectly released guard")
		}
		original := lastReceived()
		setMode("")
		check(request("POST", "/metadata/schema-family-publications/"+out.ID+"/resume", plan.ETag, nil), 200, nil)
		if familyHash(original) != familyHash(lastReceived()) {
			t.Fatal("recovery changed member operations")
		}
	})

	t.Run("known rejection releases intent", func(t *testing.T) {
		draft := addDraft("追加六")
		plan := preview(draft)
		setMode("reject")
		w := publish(draft, plan)
		check(w, 422, nil)
		out := publication(w)
		if out.Status != "rejected" || guard() != "" {
			t.Fatal("safe rejection left guard owned")
		}
		setMode("")
		check(publish(draft, plan), 200, nil)
		if lastReceived().OperationID == out.ID {
			t.Fatal("new publication reused a rejected operation")
		}
		check(request("GET", lookup(plan), "", nil), 409, nil)
	})

	t.Run("revocation before commit requires authorized recovery", func(t *testing.T) {
		draft := addDraft("追加七")
		plan := preview(draft)
		old := current(rootID)
		setMode("revoke")
		w := publish(draft, plan)
		check(w, 403, nil)
		if strings.Contains(w.Body.String(), childID) || strings.Contains(w.Body.String(), "保密后代") {
			t.Fatal("revocation response leaked old member details")
		}
		out := publication(w)
		if current(rootID).ETag != old.ETag || guard() != out.ID {
			t.Fatal("revocation did not block commit")
		}
		check(request("POST", "/metadata/schema-family-publications/"+out.ID+"/resume", plan.ETag, nil), 403, nil)
		setMode("")
		check(requestAs("other-admin", tenant, "POST", "/metadata/schema-family-publications/"+out.ID+"/resume", plan.ETag, nil), 200, nil)
		setDeny("")
	})

	t.Run("concurrent retries keep one intent and audit", func(t *testing.T) {
		draft := addDraft("并发追加")
		plan := preview(draft)
		responses := make(chan *httptest.ResponseRecorder, 2)
		for i := 0; i < 2; i++ {
			go func() { responses <- publish(draft, plan) }()
		}
		var first c.SchemaFamilyPublication
		for i := 0; i < 2; i++ {
			w := <-responses
			var out c.SchemaFamilyPublication
			check(w, 200, &out)
			if i == 0 {
				first = out
			} else if first.ID != out.ID {
				t.Fatal("concurrent retries created different intents")
			}
		}
		var events int
		if e := db.QueryRow("SELECT COUNT(*) FROM af_meta_outbox WHERE tenant_id=? AND id=?", tenant, first.ID).Scan(&events); e != nil || events != 1 {
			t.Fatalf("concurrent audit: %d (query error: %T)", events, e)
		}
	})

	t.Run("middle-root includes external ancestor context", func(t *testing.T) {
		oldChild, oldRoot := current(childID), current(rootID)
		d := oldChild.Definition
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: c.NewID(), Name: "中间层追加", DataType: "string", Nullable: true})
		var draft c.CurrentDefinition
		check(request("PUT", "/metadata/definitions/"+childID+"/draft", oldChild.ETag, d), 200, &draft)
		var plan c.SchemaFamilyPreview
		check(request("POST", "/metadata/definitions/"+childID+"/family-preview", draft.ETag, nil), 200, &plan)
		if len(plan.Members) != 2 || plan.RootID != childID {
			t.Fatal("middle-root migrated unrelated ancestors")
		}
		changed := oldRoot.Definition
		changed.Description = "ancestor changed after preview"
		raw, _ := json.Marshal(changed)
		if _, e := db.Exec("UPDATE af_meta_definitions SET current_json=?,current_digest=? WHERE tenant_id=? AND id=?", string(raw), digestDefinition(changed), tenant, rootID); e != nil {
			t.Fatalf("change external ancestor: %T", e)
		}
		check(request("POST", "/metadata/definitions/"+childID+"/family-publish", draft.ETag, c.SchemaFamilyPublishRequest{PlanETag: plan.ETag}), 409, nil)
		check(request("POST", "/metadata/definitions/"+childID+"/family-preview", draft.ETag, nil), 200, &plan)
		var out c.SchemaFamilyPublication
		check(request("POST", "/metadata/definitions/"+childID+"/family-publish", draft.ETag, c.SchemaFamilyPublishRequest{PlanETag: plan.ETag}), 200, &out)
		if len(out.Members) != 2 || out.PlanETag != plan.ETag || current(rootID).ETag != digestDefinition(changed) {
			t.Fatal("middle subtree did not preserve ancestor")
		}
	})

	t.Run("metadata names operands and original-operation recovery", func(t *testing.T) {
		oldRoot, oldChild, oldGrand := current(rootID), current(childID), current(grandID)
		candidate := cloneLinkDefinition(oldRoot.Definition)
		candidate.Schema.Properties[0].Name = "子类字段"
		var conflicting c.CurrentDefinition
		check(request("PUT", "/metadata/definitions/"+rootID+"/draft", oldRoot.ETag, candidate), 200, &conflicting)
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", conflicting.ETag, nil), 422, nil)

		candidate = cloneLinkDefinition(oldRoot.Definition)
		candidate.Schema.Properties[0].Name = "统一字段新名称"
		candidate.Schema.Indexes[0].Name = "统一索引新名称"
		for i := range candidate.Schema.Properties {
			field := &candidate.Schema.Properties[i]
			if field.ID == computed {
				field.Name = "新公式合计"
				field.Calculation.Expression.Args[1].FieldID = third
			}
		}
		var draft c.CurrentDefinition
		check(request("PUT", "/metadata/definitions/"+rootID+"/draft", conflicting.ETag, candidate), 200, &draft)
		plan := preview(draft)
		if plan.ChangeKind != c.SchemaFamilyMetadataV1 || plan.ETag != preview(draft).ETag {
			t.Fatal("metadata kind/hash not preserved")
		}
		for _, member := range plan.Members {
			if len(member.Statements) != 0 {
				t.Fatal("metadata preview included DDL")
			}
		}

		restoreAudit := failDefinitionAudit(t, db, tenant, grandID, "definition.activated")
		failed := publish(draft, plan)
		check(failed, 503, nil)
		interrupted := publication(failed)
		original := lastReceived()
		if interrupted.ChangeKind != c.SchemaFamilyMetadataV1 || interrupted.PlanETag != plan.ETag || original.ChangeKind != c.SchemaFamilyMetadataV1 {
			t.Fatal("lost metadata kind from durable intent")
		}
		for _, before := range []c.CurrentDefinition{oldRoot, oldChild, oldGrand} {
			if current(before.Definition.ID).ETag != before.ETag {
				t.Fatal("metadata audit failure partially committed")
			}
		}
		restoreAudit()
		setMode("activation")
		path := "/metadata/schema-family-publications/" + interrupted.ID
		check(request("POST", path+"/resume", plan.ETag, nil), 503, nil)
		if familyHash(original) != familyHash(lastReceived()) {
			t.Fatal("metadata resume changed manifest")
		}
		var stored c.SchemaFamilyPublication
		check(request("GET", path, "", nil), 200, &stored)
		if stored.Status != "activation_pending" || stored.ChangeKind != c.SchemaFamilyMetadataV1 {
			t.Fatal("metadata operation did not reach activation")
		}
		setMode("")
		var completed c.SchemaFamilyPublication
		check(request("POST", path+"/resume", plan.ETag, nil), 200, &completed)
		if completed.ChangeKind != c.SchemaFamilyMetadataV1 || guard() != "" {
			t.Fatal("metadata recovery not completed")
		}
		for _, id := range []string{rootID, childID, grandID} {
			got := current(id).Definition
			if got.Schema.Properties[0].ID != oldRoot.Definition.Schema.Properties[0].ID || got.Schema.Properties[0].Name != "统一字段新名称" || got.Schema.Indexes[0].ID != indexID || got.Schema.Indexes[0].Name != "统一索引新名称" {
				t.Fatal("names or stable identity not propagated")
			}
			for _, field := range got.Schema.Properties {
				if field.ID == computed && (field.Calculation.Expression.Args[1].FieldID != third || field.Calculation.Expression.Op != "add") {
					t.Fatal("formula inputs not propagated")
				}
			}
		}
		check(publish(draft, plan), 200, nil)

		// A child cannot use its own metadata update to override an inherited
		// declaration from an external ancestor.
		gotChild := current(childID)
		invalid := cloneLinkDefinition(gotChild.Definition)
		invalid.Schema.Properties[0].Name = "非法覆盖祖先名称"
		check(request("PUT", "/metadata/definitions/"+childID+"/draft", gotChild.ETag, invalid), 422, nil)

		gotRoot := current(rootID)
		invalid = cloneLinkDefinition(gotRoot.Definition)
		for i := range invalid.Schema.Properties {
			if invalid.Schema.Properties[i].ID == computed {
				invalid.Schema.Properties[i].Calculation.Expression.Args[1].FieldID = c.NewID()
			}
		}
		check(request("PUT", "/metadata/definitions/"+rootID+"/draft", gotRoot.ETag, invalid), 422, nil)
	})

	t.Run("alteration rechecks all-member hidden references and policies", func(t *testing.T) {
		oldRoot, oldChild, oldGrand := current(rootID), current(childID), current(grandID)
		affectedID := oldRoot.Definition.Schema.Properties[0].ID
		candidate := cloneLinkDefinition(oldRoot.Definition)
		candidate.Schema.Properties[0].DataType = "text"
		candidate.Schema.Indexes[0].FieldIDs = []string{left}
		var draft c.CurrentDefinition
		check(request("PUT", "/metadata/definitions/"+rootID+"/draft", oldRoot.ETag, candidate), 200, &draft)
		policy := c.PermissionPolicy{Rules: []c.PermissionRule{{ID: c.NewID(), RoleID: c.NewID(), Operation: "instance.read", Effect: "allow", ResourceID: grandID, ReadFields: []string{affectedID}}}}
		policyRaw, _ := json.Marshal(policy)
		setPolicy := func(raw []byte, isDraft bool) {
			t.Helper()
			currentPolicy, draftPolicy := any(string(raw)), any(nil)
			if isDraft {
				currentPolicy, draftPolicy = `{"rules":[]}`, string(raw)
			}
			upsert := "INSERT INTO af_identity_tenants (tenant_id,authorization_state,current_policy,draft_policy,policy_etag) VALUES (?,?,?,?,?) "
			if driver == "postgresql" {
				upsert += "ON CONFLICT (tenant_id) DO UPDATE SET current_policy=EXCLUDED.current_policy,draft_policy=EXCLUDED.draft_policy"
			} else {
				upsert += "ON DUPLICATE KEY UPDATE current_policy=VALUES(current_policy),draft_policy=VALUES(draft_policy)"
			}
			if _, e := db.Exec(upsert, tenant, strings.Repeat("a", 64), currentPolicy, draftPolicy, strings.Repeat("b", 64)); e != nil {
				t.Fatalf("write policy fixture: %T", e)
			}
		}
		plan := preview(draft)
		if plan.ChangeKind != c.SchemaFamilyAlterationV1 {
			t.Fatal("wrong widening plan")
		}
		setPolicy(policyRaw, false)
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 422, nil)
		check(publish(draft, plan), 422, nil)
		if guard() != "" {
			t.Fatal("policy rejection registered an intent")
		}
		setPolicy(policyRaw, true)
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 422, nil)
		setPolicy([]byte(`{"rules":[]}`), false)

		// The caller never requests this function's body. Its private current
		// and draft reads nevertheless block the grandchild's field widening.
		hidden := c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: category2, GroupID: group2, Kind: c.KindFunction, Name: "不可泄漏的读取函数", Function: &c.Callable{SideEffects: "none", RecordRead: &c.ActionRecordRead{SchemaID: grandID, FieldIDs: []string{affectedID}}}}
		stateMu.Lock()
		hiddenReference = hidden.ID
		stateMu.Unlock()
		hiddenRaw, _ := json.Marshal(hidden)
		if _, e := db.Exec("INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,current_json,current_digest,status) VALUES (?,?,?,?,?,?,?,?,?,'active')", hidden.ID, tenant, hidden.CategoryID, hidden.GroupID, hidden.Kind, hidden.Name, []byte(hidden.Name), string(hiddenRaw), digestDefinition(hidden)); e != nil {
			t.Fatalf("insert hidden reference: %T", e)
		}
		check(request("GET", "/metadata/definitions/"+hidden.ID, "", nil), 404, nil)
		blocked := request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil)
		check(blocked, 422, nil)
		if strings.Contains(blocked.Body.String(), hidden.ID) || strings.Contains(blocked.Body.String(), hidden.Name) {
			t.Fatal("field impact leaked hidden reference")
		}
		if _, e := db.Exec("UPDATE af_meta_definitions SET current_json=NULL,current_digest='',draft_json=?,draft_digest=?,status='draft' WHERE tenant_id=? AND id=?", string(hiddenRaw), digestDefinition(hidden), tenant, hidden.ID); e != nil {
			t.Fatalf("set hidden draft: %T", e)
		}
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 422, nil)
		if _, e := db.Exec("DELETE FROM af_meta_definitions WHERE tenant_id=? AND id=?", tenant, hidden.ID); e != nil {
			t.Fatalf("delete hidden reference: %T", e)
		}

		// A reference added directly after registration must also be found at
		// final commit. Normal policy HTTP additionally uses the pending guard.
		setMode("missing")
		failed := publish(draft, preview(draft))
		check(failed, 503, nil)
		operation := publication(failed)
		setPolicy(policyRaw, false)
		setMode("")
		path := "/metadata/schema-family-publications/" + operation.ID + "/resume"
		check(request("POST", path, operation.PlanETag, nil), 503, nil)
		for _, before := range []c.CurrentDefinition{oldRoot, oldChild, oldGrand} {
			if current(before.Definition.ID).ETag != before.ETag {
				t.Fatal("late reference partially committed family")
			}
		}
		setPolicy([]byte(`{"rules":[]}`), false)
		check(request("POST", path, operation.PlanETag, nil), 200, nil)
		for _, id := range []string{rootID, childID, grandID} {
			got := current(id).Definition
			if got.Schema.Properties[0].ID != affectedID || got.Schema.Properties[0].DataType != "text" || got.Schema.Indexes[0].ID != indexID || got.Schema.Indexes[0].FieldIDs[0] != left {
				t.Fatal("widening or index binding not propagated")
			}
		}
	})

	t.Run("real identity authorization does not self-deadlock on policy impact", func(t *testing.T) {
		old := current(rootID)
		candidate := cloneLinkDefinition(old.Definition)
		candidate.Schema.Properties[0].DataType = "longtext"
		var draft c.CurrentDefinition
		check(request("PUT", "/metadata/definitions/"+rootID+"/draft", old.ETag, candidate), 200, &draft)
		// A real identity Authorize acquires the tenant policy FOR SHARE on a
		// second connection. A write-lock impact check must follow it, never
		// precede it inside the still-open Metadata transaction.
		if _, e := db.Exec("DELETE FROM af_identity_tenants WHERE tenant_id=?", tenant); e != nil {
			t.Fatalf("remove policy fixture: %T", e)
		}
		opa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var input struct {
				Input struct {
					Runtime struct {
						Grant c.Decision `json:"grant"`
					} `json:"runtime"`
				} `json:"input"`
			}
			if e := json.NewDecoder(r.Body).Decode(&input); e != nil {
				t.Errorf("decode authorization request: %T", e)
			}
			writeJSON(w, 200, map[string]any{"result": input.Input.Runtime.Grant})
		}))
		defer opa.Close()
		accounts := identity.NewDatabaseStore(engine, &platform.OPAAuthorizer{URL: opa.URL}, "http://localhost:5173")
		if e := accounts.Bootstrap(context.Background(), tenant, "admin", "FamilyAlterationFixture!2026"); e != nil {
			t.Fatalf("bootstrap policy fixture: %T", e)
		}
		var adminID string
		if e := db.QueryRow("SELECT id FROM af_identity_users WHERE tenant_id=? AND username='admin'", tenant).Scan(&adminID); e != nil {
			t.Fatalf("read administrator ID: %T", e)
		}
		realApp := NewHandler(Config{Engine: engine, ServiceToken: strings.Repeat("f", 32), DataURL: data.URL, HTTPClient: data.Client(), CallablePolicyReferences: accounts, Authorizer: accounts})
		actualRequest := func(method, path, etag string, input any) *httptest.ResponseRecorder {
			var raw []byte
			if input != nil {
				raw, _ = json.Marshal(input)
			}
			deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r := httptest.NewRequest(method, path, bytes.NewReader(raw))
			r = r.WithContext(platform.WithPrincipal(deadline, c.Principal{TenantID: tenant, Subject: adminID}))
			r.Header.Set("If-Match", etagHeader(etag))
			out := httptest.NewRecorder()
			realApp.ServeHTTP(out, r)
			return out
		}
		var plan c.SchemaFamilyPreview
		check(actualRequest("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 200, &plan)
		var publication c.SchemaFamilyPublication
		check(actualRequest("POST", "/metadata/definitions/"+rootID+"/family-publish", draft.ETag, c.SchemaFamilyPublishRequest{PlanETag: plan.ETag}), 200, &publication)
		if publication.Status != "succeeded" || publication.ChangeKind != c.SchemaFamilyAlterationV1 {
			t.Fatal("real identity publish failed")
		}
	})

	t.Run("abstract conversion preserves descendant choices and requires separate family publication", func(t *testing.T) {
		old := current(rootID)
		candidate := cloneLinkDefinition(old.Definition)
		candidate.Schema.Abstract = false
		var draft c.CurrentDefinition
		check(request("PUT", "/metadata/definitions/"+rootID+"/draft", old.ETag, candidate), 200, &draft)
		check(request("POST", "/metadata/definitions/"+rootID+"/publish", draft.ETag, nil), 422, nil)
		plan := preview(draft)
		if plan.ChangeKind != c.SchemaFamilyAbstractV1 {
			t.Fatal("abstract change did not use dedicated family kind")
		}
		setMode("missing")
		failed := publish(draft, plan)
		check(failed, 503, nil)
		op := publication(failed)
		if !current(rootID).Definition.Schema.Abstract {
			t.Fatal("incomplete preparation changed root current")
		}
		setMode("")
		check(request("POST", "/metadata/schema-family-publications/"+op.ID+"/resume", plan.ETag, nil), 200, nil)
		if current(rootID).Definition.Schema.Abstract {
			t.Fatal("root did not become concrete")
		}
		for _, id := range []string{childID, grandID} {
			if current(id).Definition.Schema.Abstract {
				t.Fatal("root abstract flag leaked into descendant choice")
			}
		}
		old = current(rootID)
		candidate = cloneLinkDefinition(old.Definition)
		candidate.Schema.Abstract = true
		check(request("PUT", "/metadata/definitions/"+rootID+"/draft", old.ETag, candidate), 200, &draft)
		plan = preview(draft)
		check(publish(draft, plan), 200, nil)
		if !current(rootID).Definition.Schema.Abstract {
			t.Fatal("root did not become abstract")
		}
	})

	t.Run("copy instructions are per member and require every source read permission", func(t *testing.T) {
		old := current(rootID)
		candidate := cloneLinkDefinition(old.Definition)
		source := candidate.Schema.Properties[0]
		target := source
		target.ID, target.Name, target.BackfillFromFieldID = c.NewID(), "逐表复制内容", source.ID
		target.Nullable, target.Required, target.Default = true, false, nil
		candidate.Schema.Properties = append(candidate.Schema.Properties, target)
		var draft c.CurrentDefinition
		check(request("PUT", "/metadata/definitions/"+rootID+"/draft", old.ETag, candidate), 200, &draft)
		stateMu.Lock()
		denyRead = grandID
		stateMu.Unlock()
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 403, nil)
		stateMu.Lock()
		denyRead, filterRead = "", grandID
		stateMu.Unlock()
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 403, nil)
		stateMu.Lock()
		filterRead = ""
		stateMu.Unlock()
		plan := preview(draft)
		if plan.ChangeKind != c.SchemaFamilyCopyV1 {
			t.Fatal("copy request did not use its dedicated kind")
		}
		stateMu.Lock()
		denyRead = grandID
		stateMu.Unlock()
		check(publish(draft, plan), 403, nil)
		stateMu.Lock()
		denyRead = ""
		stateMu.Unlock()
		setMode("missing")
		failed := publish(draft, plan)
		check(failed, 503, nil)
		op := publication(failed)
		manifest := lastReceived()
		for _, member := range manifest.Members {
			if len(member.Copies) != 1 || member.Copies[0].TargetFieldID != target.ID || member.Copies[0].SourceFieldID != source.ID {
				t.Fatal("missing explicit per-member copy instruction")
			}
		}
		stateMu.Lock()
		denyRead = grandID
		stateMu.Unlock()
		check(request("POST", "/metadata/schema-family-publications/"+op.ID+"/resume", plan.ETag, nil), 403, nil)
		stateMu.Lock()
		denyRead = ""
		stateMu.Unlock()
		setMode("")
		check(request("POST", "/metadata/schema-family-publications/"+op.ID+"/resume", plan.ETag, nil), 200, nil)
		check(request("POST", "/metadata/schema-family-publications/"+op.ID+"/resume", plan.ETag, nil), 200, nil)
		for _, id := range []string{rootID, childID, grandID} {
			got := current(id)
			found := false
			for _, property := range got.Definition.Schema.Properties {
				if property.ID == target.ID {
					found = true
					if id == rootID && property.BackfillFromFieldID != source.ID || id != rootID && (property.BackfillFromFieldID != "" || property.InheritedFrom != rootID) {
						t.Fatal("copy command incorrectly became an inherited declaration")
					}
				}
			}
			if !found {
				t.Fatal("copy target missing in an effective member")
			}
		}
	})

	t.Run("retirement then removal reserves inherited identity permanently", func(t *testing.T) {
		old := current(rootID)
		candidate := cloneLinkDefinition(old.Definition)
		removedID := ""
		for i := range candidate.Schema.Properties {
			if candidate.Schema.Properties[i].Name == "追加一" {
				removedID = candidate.Schema.Properties[i].ID
				candidate.Schema.Properties[i].Deprecated = true
			}
		}
		if removedID == "" {
			t.Fatal("missing ordinary field fixture")
		}
		var draft c.CurrentDefinition
		check(request("PUT", "/metadata/definitions/"+rootID+"/draft", old.ETag, candidate), 200, &draft)
		var retainedPolicy string
		if e := db.QueryRow("SELECT current_policy FROM af_identity_tenants WHERE tenant_id=?", tenant).Scan(&retainedPolicy); e != nil {
			t.Fatalf("read retained policy: %T", e)
		}
		blockedPolicy, _ := json.Marshal(c.PermissionPolicy{Rules: []c.PermissionRule{{ID: c.NewID(), RoleID: c.NewID(), Operation: "instance.read", Effect: "allow", ResourceID: grandID, ReadFields: []string{removedID}}}})
		if _, e := db.Exec("UPDATE af_identity_tenants SET current_policy=? WHERE tenant_id=?", string(blockedPolicy), tenant); e != nil {
			t.Fatalf("install blocking policy: %T", e)
		}
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 422, nil)
		if _, e := db.Exec("UPDATE af_identity_tenants SET current_policy=? WHERE tenant_id=?", retainedPolicy, tenant); e != nil {
			t.Fatalf("restore retained policy: %T", e)
		}
		retirement := preview(draft)
		if retirement.ChangeKind != c.SchemaFamilyRetirementV1 {
			t.Fatal("retirement kind missing")
		}
		for _, member := range retirement.Members {
			if len(member.Statements) != 0 {
				t.Fatal("retirement unexpectedly has DDL")
			}
		}
		check(publish(draft, retirement), 200, nil)
		for _, id := range []string{rootID, childID, grandID} {
			found := false
			for _, property := range current(id).Definition.Schema.Properties {
				if property.ID == removedID {
					found = property.Deprecated
				}
			}
			if !found {
				t.Fatal("retirement not propagated")
			}
		}
		old = current(rootID)
		candidate = cloneLinkDefinition(old.Definition)
		fields := candidate.Schema.Properties[:0]
		for _, property := range candidate.Schema.Properties {
			if property.ID != removedID {
				fields = append(fields, property)
			}
		}
		candidate.Schema.Properties = fields
		candidate.Schema.DroppedFieldIDs = append(candidate.Schema.DroppedFieldIDs, removedID)
		check(request("PUT", "/metadata/definitions/"+rootID+"/draft", old.ETag, candidate), 200, &draft)
		dependent := c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: category2, GroupID: group2, Kind: c.KindFunction, Name: "孙类退役读取占用", Function: &c.Callable{SideEffects: "none", RecordRead: &c.ActionRecordRead{SchemaID: grandID, FieldIDs: []string{removedID}}}}
		dependentRaw, _ := json.Marshal(dependent)
		if _, e := db.Exec("INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,current_json,current_digest,status) VALUES (?,?,?,?,?,?,?,?,?,'active')", dependent.ID, tenant, dependent.CategoryID, dependent.GroupID, dependent.Kind, dependent.Name, []byte(dependent.Name), string(dependentRaw), digestDefinition(dependent)); e != nil {
			t.Fatalf("insert dependent definition: %T", e)
		}
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 422, nil)
		if _, e := db.Exec("DELETE FROM af_meta_definitions WHERE tenant_id=? AND id=?", tenant, dependent.ID); e != nil {
			t.Fatalf("delete dependent definition: %T", e)
		}
		stateMu.Lock()
		denyPatch = grandID
		stateMu.Unlock()
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 403, nil)
		stateMu.Lock()
		denyPatch = ""
		filterPatch = grandID
		stateMu.Unlock()
		check(request("POST", "/metadata/definitions/"+rootID+"/family-preview", draft.ETag, nil), 403, nil)
		stateMu.Lock()
		filterPatch = ""
		stateMu.Unlock()
		plan := preview(draft)
		if plan.ChangeKind != c.SchemaFamilyRemovalV1 {
			t.Fatal("removal kind missing")
		}
		stateMu.Lock()
		denyPatch = grandID
		stateMu.Unlock()
		check(publish(draft, plan), 403, nil)
		stateMu.Lock()
		denyPatch = ""
		stateMu.Unlock()
		setMode("missing")
		failed := publish(draft, plan)
		check(failed, 503, nil)
		op := publication(failed)
		stateMu.Lock()
		denyPatch = grandID
		stateMu.Unlock()
		check(request("POST", "/metadata/schema-family-publications/"+op.ID+"/resume", plan.ETag, nil), 403, nil)
		stateMu.Lock()
		denyPatch = ""
		stateMu.Unlock()
		setMode("")
		restoreAudit := failDefinitionAudit(t, db, tenant, grandID, "definition.activated")
		check(request("POST", "/metadata/schema-family-publications/"+op.ID+"/resume", plan.ETag, nil), 503, nil)
		for _, id := range []string{rootID, childID, grandID} {
			if len(c.EffectiveDroppedFieldIDs(current(id).Definition.Schema)) != 0 {
				t.Fatal("failed audit partially switched tombstones")
			}
		}
		restoreAudit()
		check(request("POST", "/metadata/schema-family-publications/"+op.ID+"/resume", plan.ETag, nil), 200, nil)
		for _, id := range []string{rootID, childID, grandID} {
			got := current(id)
			if id == rootID {
				if len(got.Definition.Schema.DroppedFieldIDs) != 1 {
					t.Fatal("root local tombstone missing")
				}
			} else if len(got.Definition.Schema.DroppedFieldIDs) != 0 || len(got.Definition.Schema.InheritedDroppedFields) != 1 || got.Definition.Schema.InheritedDroppedFields[0].InheritedFrom != rootID {
				t.Fatal("derived tombstone origin not preserved")
			}
			reused := cloneLinkDefinition(got.Definition)
			reused.Schema.Properties = append(reused.Schema.Properties, c.Property{ID: removedID, Name: "试图复用", DataType: "string", Nullable: true})
			check(request("PUT", "/metadata/definitions/"+id+"/draft", got.ETag, reused), 422, nil)
		}
		newChild := c.Definition{Kind: c.KindSchema, CategoryID: category2, GroupID: group2, Name: "删除后新建子类", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", BaseSchemaRef: &c.SchemaReference{ID: childID}, Properties: []c.Property{{ID: c.NewID(), Name: "本地记录名", DataType: "string", Nullable: true}}}}
		var created c.CurrentDefinition
		check(request("POST", "/metadata/definitions", "", newChild), 201, &created)
		if len(created.Definition.Schema.InheritedDroppedFields) != 1 || created.Definition.Schema.InheritedDroppedFields[0].InheritedFrom != rootID {
			t.Fatal("new descendant lost historical tombstone")
		}
		check(request("POST", "/metadata/definitions/"+created.Definition.ID+"/publish", created.ETag, nil), 200, nil)
		newChild.Name = "禁止本地预约祖先字段"
		newChild.Schema.DroppedFieldIDs = []string{removedID}
		check(request("POST", "/metadata/definitions", "", newChild), 422, nil)

		// A legacy child that reused an ID now reserved by its parent must not
		// cause automatic current rewriting or silently drop the local column.
		parent := current(rootID)
		legacyConflict := cloneLinkDefinition(parent.Definition)
		childLocal := current(childID).Definition.Schema.Properties
		conflictID := childLocal[len(childLocal)-1].ID
		legacyConflict.Schema.DroppedFieldIDs = append(legacyConflict.Schema.DroppedFieldIDs, conflictID)
		raw, _ := json.Marshal(legacyConflict)
		if _, e := db.Exec("UPDATE af_meta_definitions SET current_json=?,current_digest=? WHERE tenant_id=? AND id=?", string(raw), digestDefinition(legacyConflict), tenant, rootID); e != nil {
			t.Fatalf("write legacy conflict: %T", e)
		}
		legacyChild := current(childID)
		check(request("PUT", "/metadata/definitions/"+childID+"/draft", legacyChild.ETag, legacyChild.Definition), 422, nil)
		if current(childID).ETag != legacyChild.ETag {
			t.Fatal("legacy conflict changed current")
		}
	})
}
