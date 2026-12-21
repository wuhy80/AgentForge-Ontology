package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

// The real Metadata DB exercises one-time binding, dependency validation and
// immutable publication. Data is a request-bound stub; no Link DDL is claimed.
func TestMySQLLinkMappingLifecycleAndIsolation(t *testing.T) {
	testLinkMappingLifecycleAndIsolation(t, "mysql")
}

func TestPostgreSQLLinkMappingLifecycleAndIsolation(t *testing.T) {
	testLinkMappingLifecycleAndIsolation(t, "postgresql")
}

func testLinkMappingLifecycleAndIsolation(t *testing.T, driver string) {
	t.Helper()
	engine := metadataTestEngine(t, driver)
	db := databaseFor(engine)
	tenant, otherTenant := "link-mapping-"+c.NewID(), "link-mapping-"+c.NewID()
	defer func() {
		for _, table := range []string{"af_meta_dependencies", "af_meta_outbox", "af_meta_publications", "af_meta_definitions", "af_meta_organizations", "af_meta_tenant_guards"} {
			if _, err := db.Exec("DELETE FROM "+table+" WHERE tenant_id IN (?,?)", tenant, otherTenant); err != nil {
				t.Errorf("clean isolated Link tenant: %T", err)
			}
		}
	}()
	var mappedPrepares, mappedActivations atomic.Int32
	var rejectOrphans atomic.Bool
	data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rejectOrphans.Load() && (r.URL.Path == "/internal/publications/preview" || r.URL.Path == "/internal/publications/prepare") {
			writeJSON(w, 422, c.Error{Code: "composition_orphans", Message: "private Data details", FieldID: "hidden"})
			return
		}
		if r.URL.Path == "/internal/publications/prepare" {
			var req c.PrepareRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode coordination request: %T", err)
			}
			if req.Definition.Link != nil && req.Definition.Link.StorageBinding != nil {
				mappedPrepares.Add(1)
				if req.PreviousDigest == "" && !req.Definition.Link.Composition || req.Definition.Link.StorageBinding.Mode != "managed" {
					t.Error("one-time binding lost previous identity")
				}
			}
			writeJSON(w, 200, c.PrepareResult{OperationID: req.OperationID, Status: "prepared"})
			return
		}
		if r.URL.Path == "/internal/publications/activate" {
			var req c.ActivateRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode coordination request: %T", err)
			}
			var raw string
			if err := db.QueryRow("SELECT current_json FROM af_meta_definitions WHERE tenant_id=? AND id=?", r.Header.Get("X-Tenant-ID"), req.DefinitionID).Scan(&raw); err != nil {
				t.Errorf("read fixture state: %T", err)
			}
			var current c.Definition
			_ = json.Unmarshal([]byte(raw), &current)
			if current.Link != nil && current.Link.StorageBinding != nil {
				mappedActivations.Add(1)
			}
			writeJSON(w, 200, map[string]string{"status": "ready"})
			return
		}
		w.WriteHeader(404)
	}))
	defer data.Close()
	deniedID := ""
	api := NewHandler(Config{Engine: engine, DataURL: data.URL, ServiceToken: strings.Repeat("x", 32), Authorizer: authorizerFunc(func(_ context.Context, principal c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		return c.Decision{Allow: principal.Subject != "restricted" || req.ResourceID != deniedID}, nil
	})})
	request := func(method, path, tenantID, etag string, body any) *httptest.ResponseRecorder {
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(raw))
		r = r.WithContext(platform.WithPrincipal(r.Context(), c.Principal{Subject: "link-author", TenantID: tenantID}))
		if etag != "" {
			r.Header.Set("If-Match", etagHeader(etag))
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		return w
	}
	decode := func(w *httptest.ResponseRecorder, status int, out any) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("HTTP %d, want %d", w.Code, status)
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatalf("decode response: %T", err)
			}
		}
	}
	organizations := func(tenantID string) (c.Organization, c.Organization) {
		var category, group c.Organization
		decode(request("POST", "/metadata/categories", tenantID, "", map[string]string{"name": "关系映射"}), 201, &category)
		decode(request("POST", "/metadata/groups", tenantID, "", map[string]string{"name": "关系测试", "categoryId": category.ID}), 201, &group)
		return category, group
	}
	category, group := organizations(tenant)
	otherCategory, otherGroup := organizations(otherTenant)
	publish := func(tenantID string, record c.CurrentDefinition) {
		t.Helper()
		var pub c.Publication
		decode(request("POST", "/metadata/definitions/"+record.Definition.ID+"/publish", tenantID, record.ETag, nil), 200, &pub)
		if pub.Status != "succeeded" {
			t.Fatal("publication incomplete")
		}
	}
	schema := func(tenantID, categoryID, groupID, name string, active bool) c.CurrentDefinition {
		d := validSchema()
		d.ID, d.TenantID, d.CategoryID, d.GroupID, d.Name = "", "", categoryID, groupID, name
		var record c.CurrentDefinition
		decode(request("POST", "/metadata/definitions", tenantID, "", d), 201, &record)
		if active {
			publish(tenantID, record)
		}
		return record
	}
	t.Run("delete only empty directories", func(t *testing.T) {
		var emptyCategory, emptyGroup c.Organization
		response := request("POST", "/metadata/categories", tenant, "", map[string]string{"name": "Removable"})
		if response.Code != 201 || json.Unmarshal(response.Body.Bytes(), &emptyCategory) != nil {
			t.Fatal("create category")
		}
		response = request("POST", "/metadata/groups", tenant, "", map[string]string{"name": "Empty", "categoryId": emptyCategory.ID})
		if response.Code != 201 || json.Unmarshal(response.Body.Bytes(), &emptyGroup) != nil {
			t.Fatal("create group")
		}
		categoryPath := "/metadata/categories/" + emptyCategory.ID + "?previousName=Removable"
		groupPath := "/metadata/groups/" + emptyGroup.ID + "?previousName=Empty"
		for _, step := range []struct {
			tenant, path string
			status       int
		}{{tenant, categoryPath, 409}, {otherTenant, groupPath, 404}, {tenant, groupPath, 204}, {tenant, categoryPath, 204}} {
			if r := request("DELETE", step.path, step.tenant, "", nil); r.Code != step.status {
				t.Fatalf("delete directory got %d want %d", r.Code, step.status)
			}
		}
	})
	source := schema(tenant, category.ID, group.ID, "笔记", true)
	var destination c.Organization
	decode(request("POST", "/metadata/groups", tenant, "", map[string]string{"name": "待整理", "categoryId": category.ID}), 201, &destination)
	renamePath := "/metadata/groups/" + destination.ID
	rename := map[string]string{"name": "已整理", "previousName": destination.Name}
	decode(request("PUT", renamePath, otherTenant, "", rename), 404, nil)
	var renamed c.Organization
	decode(request("PUT", renamePath, tenant, "", rename), 200, &renamed)
	decode(request("PUT", renamePath, tenant, "", rename), 200, nil)
	decode(request("PUT", renamePath, tenant, "", map[string]string{"name": "其他名称", "previousName": destination.Name}), 409, nil)
	if renamed.ID != destination.ID || renamed.CategoryID != category.ID || renamed.Name != "已整理" {
		t.Fatal("rename changed directory identity")
	}
	renameCategory := map[string]string{"name": "关系管理", "previousName": category.Name}
	decode(request("PUT", "/metadata/categories/"+category.ID, tenant, "", renameCategory), 200, &renamed)
	if renamed.ID != category.ID || renamed.Name != "关系管理" {
		t.Fatal("category rename changed directory identity")
	}
	move := source.Definition
	move.GroupID = otherGroup.ID
	sourcePath := "/metadata/definitions/" + source.Definition.ID
	decode(request("PUT", sourcePath+"/draft", tenant, source.ETag, move), 404, nil)
	move.GroupID = destination.ID
	var moved c.CurrentDefinition
	decode(request("PUT", sourcePath+"/draft", tenant, source.ETag, move), 200, &moved)
	t.Run("draft move protects destination group", func(t *testing.T) {
		var result c.Error
		response := request("DELETE", renamePath+"?previousName=已整理", tenant, "", nil)
		if response.Code != 409 || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Code != "organization_not_empty" {
			t.Fatal("group used only by draft was not protected")
		}
	})
	var published c.CurrentDefinition
	decode(request("GET", sourcePath, tenant, "", nil), 200, &published)
	if published.Definition.GroupID != group.ID {
		t.Fatal("draft move changed the active definition")
	}
	publish(tenant, moved)
	decode(request("GET", sourcePath, tenant, "", nil), 200, &published)
	if published.Definition.GroupID != destination.ID || published.Definition.ID != source.Definition.ID {
		t.Fatal("published move changed definition identity")
	}
	target := schema(tenant, category.ID, group.ID, "标签", true)
	draftEndpoint := schema(tenant, category.ID, group.ID, "未发布", false)
	foreign := schema(otherTenant, otherCategory.ID, otherGroup.ID, "外租户", true)
	d := validLinkMappingDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = "", "", category.ID, group.ID
	d.Link.SourceSchemaID, d.Link.TargetSchemaID = source.Definition.ID, target.Definition.ID
	d.Link.Cardinality = "1:N"
	for _, id := range []string{draftEndpoint.Definition.ID, foreign.Definition.ID, c.NewID()} {
		invalid := cloneLinkDefinition(d)
		invalid.Link.TargetSchemaID = id
		decode(request("POST", "/metadata/definitions", tenant, "", invalid), 422, nil)
	}
	var current c.CurrentDefinition
	decode(request("POST", "/metadata/definitions", tenant, "", d), 201, &current)
	publish(tenant, current)
	// Exercise the database-backed direction-discovery route: DISTINCT combined
	// with ORDER BY an unselected ID must not turn the directory into HTTP 500.
	createLink := func(tenantID, categoryID, groupID, name, sourceID, targetID string, active bool) c.CurrentDefinition {
		t.Helper()
		definition := validLinkMappingDefinition()
		definition.ID, definition.TenantID, definition.CategoryID, definition.GroupID, definition.Name = "", "", categoryID, groupID, name
		definition.Link.SourceSchemaID, definition.Link.TargetSchemaID = sourceID, targetID
		definition.Link.ForwardName, definition.Link.ReverseName = name+"正向", name+"反向"
		var record c.CurrentDefinition
		decode(request("POST", "/metadata/definitions", tenantID, "", definition), 201, &record)
		if active {
			publish(tenantID, record)
		}
		return record
	}
	self := createLink(tenant, category.ID, group.ID, "自身目录关系", source.Definition.ID, source.Definition.ID, true)
	createLink(tenant, category.ID, group.ID, "未生效目录关系", target.Definition.ID, source.Definition.ID, false)
	createLink(tenant, category.ID, group.ID, "无关目录关系", target.Definition.ID, target.Definition.ID, true)
	foreignLink := createLink(otherTenant, otherCategory.ID, otherGroup.ID, "外租户目录关系", foreign.Definition.ID, foreign.Definition.ID, true)
	type navigation struct {
		LinkRef struct {
			ID string `json:"id"`
		} `json:"linkRef"`
		Direction          string `json:"direction"`
		Name               string `json:"name"`
		SourceSchemaID     string `json:"sourceSchemaId"`
		TargetSchemaID     string `json:"targetSchemaId"`
		Cardinality        string `json:"cardinality"`
		StorageMode        string `json:"storageMode"`
		RequiredOwner      bool   `json:"requiredOwner"`
		CascadeDeleteParts bool   `json:"cascadeDeleteParts"`
	}
	directory := func(schemaID, tenantID, subject string, status int) []navigation {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/metadata/schemas/"+schemaID+"/links", nil)
		r = r.WithContext(platform.WithPrincipal(r.Context(), c.Principal{Subject: subject, TenantID: tenantID}))
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if status != http.StatusOK {
			decode(w, status, nil)
			return nil
		}
		var result struct {
			Data []navigation `json:"data"`
		}
		decode(w, status, &result)
		return result.Data
	}
	items := directory(source.Definition.ID, tenant, "link-author", http.StatusOK)
	if len(items) != 3 {
		t.Fatalf("source directory must contain one outgoing and both self directions, got %d", len(items))
	}
	seen := map[string]bool{}
	for i, item := range items {
		key := item.LinkRef.ID + ":" + item.Direction
		if seen[key] || (i > 0 && items[i-1].LinkRef.ID > item.LinkRef.ID) {
			t.Fatal("directory duplicated or reordered a Link")
		}
		seen[key] = true
		if item.StorageMode != "managed" {
			t.Fatal("directory lost logical Link storage mode")
		}
		if item.SourceSchemaID != source.Definition.ID {
			t.Fatal("navigation origin differs from requested Schema")
		}
		if item.LinkRef.ID == current.Definition.ID {
			if item.Direction != "out" || item.Name != current.Definition.Link.ForwardName || item.TargetSchemaID != target.Definition.ID || item.Cardinality != "1:N" {
				t.Fatal("invalid outgoing navigation")
			}
		} else if item.LinkRef.ID != self.Definition.ID || item.TargetSchemaID != source.Definition.ID {
			t.Fatal("draft, unrelated or foreign Link leaked into directory")
		}
	}
	if !seen[self.Definition.ID+":out"] || !seen[self.Definition.ID+":in"] {
		t.Fatal("self relation lost a direction")
	}
	foundReverse := false
	for _, item := range directory(target.Definition.ID, tenant, "link-author", http.StatusOK) {
		if item.LinkRef.ID == current.Definition.ID {
			foundReverse = true
			if item.Direction != "in" || item.Name != current.Definition.Link.ReverseName || item.TargetSchemaID != source.Definition.ID || item.Cardinality != "N:1" {
				t.Fatal("invalid reverse navigation")
			}
		}
	}
	if !foundReverse {
		t.Fatal("target directory lost its incoming relation")
	}
	for _, hidden := range []string{current.Definition.ID, target.Definition.ID} {
		deniedID = hidden
		if items := directory(source.Definition.ID, tenant, "restricted", http.StatusOK); len(items) != 2 || items[0].LinkRef.ID != self.Definition.ID || items[1].LinkRef.ID != self.Definition.ID {
			t.Fatal("unreadable Link or opposite endpoint leaked")
		}
	}
	deniedID = source.Definition.ID
	directory(source.Definition.ID, tenant, "restricted", http.StatusForbidden)
	directory(source.Definition.ID, otherTenant, "link-author", http.StatusNotFound)
	directory(foreign.Definition.ID, tenant, "link-author", http.StatusNotFound)
	directory(draftEndpoint.Definition.ID, tenant, "link-author", http.StatusNotFound)
	if items := directory(foreign.Definition.ID, otherTenant, "link-author", http.StatusOK); len(items) != 2 || items[0].LinkRef.ID != foreignLink.Definition.ID || items[1].LinkRef.ID != foreignLink.Definition.ID {
		t.Fatal("foreign tenant directory was not isolated")
	}
	bound := cloneLinkDefinition(current.Definition)
	bound.Link.StorageBinding = &c.LinkStorageBinding{Mode: "managed"}
	var draft c.CurrentDefinition
	decode(request("PUT", "/metadata/definitions/"+bound.ID+"/draft", tenant, current.ETag, bound), 200, &draft)
	decode(request("PUT", "/metadata/definitions/"+bound.ID+"/draft", tenant, current.ETag, bound), 412, nil)
	var unchanged c.CurrentDefinition
	decode(request("GET", "/metadata/definitions/"+bound.ID, tenant, "", nil), 200, &unchanged)
	if unchanged.Definition.Link.StorageBinding != nil {
		t.Fatal("draft binding leaked into current")
	}
	if _, err := db.Exec("UPDATE af_meta_definitions SET status='draft' WHERE tenant_id=? AND id=?", tenant, target.Definition.ID); err != nil {
		t.Fatalf("update definition fixture: %T", err)
	}
	decode(request("POST", "/metadata/definitions/"+bound.ID+"/publish", tenant, draft.ETag, nil), 422, nil)
	if _, err := db.Exec("UPDATE af_meta_definitions SET status='active' WHERE tenant_id=? AND id=?", tenant, target.Definition.ID); err != nil {
		t.Fatalf("update definition fixture: %T", err)
	}
	publish(tenant, draft)
	if mappedPrepares.Load() != 1 || mappedActivations.Load() != 1 {
		t.Fatalf("bound publication skipped Data coordination: %d/%d", mappedPrepares.Load(), mappedActivations.Load())
	}
	decode(request("GET", "/metadata/definitions/"+bound.ID, tenant, "", nil), 200, &current)
	changed := cloneLinkDefinition(current.Definition)
	changed.Link.StorageBinding = nil
	decode(request("PUT", "/metadata/definitions/"+bound.ID+"/draft", tenant, current.ETag, changed), 200, &draft)
	decode(request("POST", "/metadata/definitions/"+bound.ID+"/preview", tenant, draft.ETag, nil), 422, nil)
	decode(request("POST", "/metadata/definitions/"+bound.ID+"/publish", tenant, draft.ETag, nil), 422, nil)
	if mappedPrepares.Load() != 1 {
		t.Fatal("unsupported binding removal reached Data")
	}

	// A required self-composition may be enabled only once a different
	// active managed composition makes the part model reachable from a root.
	part := compositionDefinition()
	part.ID, part.TenantID, part.CategoryID, part.GroupID = "", "", category.ID, group.ID
	part.Name = "标签部件"
	part.Link.CascadeDeleteParts = true
	part.Link.SourceSchemaID, part.Link.TargetSchemaID = target.Definition.ID, target.Definition.ID
	var optional, required c.CurrentDefinition
	decode(request("POST", "/metadata/definitions", tenant, "", part), 201, &optional)
	publish(tenant, optional)
	part = cloneLinkDefinition(optional.Definition)
	part.Link.RequiredOwner = true
	path := "/metadata/definitions/" + part.ID
	removed := cloneLinkDefinition(optional.Definition)
	removed.Link.CascadeDeleteParts = false
	decode(request("PUT", path+"/draft", tenant, optional.ETag, removed), 422, nil)
	decode(request("PUT", path+"/draft", tenant, optional.ETag, part), 200, &required)
	entry := cloneLinkDefinition(optional.Definition)
	entry.Link.CascadeDeleteParts = false
	entry.ID, entry.Name, entry.Link.SourceSchemaID = "", "笔记组合标签", source.Definition.ID
	var root c.CurrentDefinition
	decode(request("POST", "/metadata/definitions", tenant, "", entry), 201, &root)
	for _, route := range []string{"/preview", "/publish"} {
		var failure c.Error
		decode(request("POST", path+route, tenant, required.ETag, nil), 422, &failure)
		if failure.Code != "composition_without_root" {
			t.Fatal("draft or ordinary Link counted as a root")
		}
	}
	publish(tenant, root)
	added := cloneLinkDefinition(root.Definition)
	added.Link.CascadeDeleteParts = true
	decode(request("PUT", "/metadata/definitions/"+added.ID+"/draft", tenant, root.ETag, added), 422, nil)
	rejectOrphans.Store(true)
	want := c.Error{Code: "composition_orphans", Message: "已有部件缺少组合归属，请先为所有部件建立归属"}
	var preview c.Error
	decode(request("POST", path+"/preview", tenant, required.ETag, nil), 422, &preview)
	var rejected struct {
		Publication c.Publication
		Error       c.Error
	}
	decode(request("POST", path+"/publish", tenant, required.ETag, nil), 422, &rejected)
	if preview != want || rejected.Error != want || rejected.Publication.Status != "rejected" || rejected.Publication.Error != want.Message {
		t.Fatal("unsafe or missing orphan rejection")
	}
	rejectOrphans.Store(false)
	publish(tenant, required)
	var directions []string
	for _, item := range directory(target.Definition.ID, tenant, "link-author", http.StatusOK) {
		if item.CascadeDeleteParts != (item.LinkRef.ID == part.ID) {
			t.Fatal("cascade setting differs from the published Link")
		}
		if item.RequiredOwner {
			if item.LinkRef.ID != part.ID {
				t.Fatal("another Link inherited the declaration")
			}
			directions = append(directions, item.Direction)
		}
	}
	if strings.Join(directions, ",") != "out,in" {
		t.Fatal("missing required ownership in directory")
	}
	decode(request("POST", "/metadata/definitions/"+root.Definition.ID+"/disable", tenant, root.ETag, nil), 422, &preview)
	if preview.Code != "composition_without_root" {
		t.Fatal("last path to an independent whole was removed")
	}
}
