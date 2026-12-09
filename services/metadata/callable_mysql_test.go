package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

func TestMySQLPythonPublicationAndActionBinding(t *testing.T) {
	dsn := os.Getenv("METADATA_TEST_DSN")
	if dsn == "" {
		t.Skip("set METADATA_TEST_DSN for isolated Python publication lifecycle")
	}
	engine, err := storage.Open(context.Background(), storage.Config{Driver: "mysql", DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	if err := storage.Migrate(context.Background(), engine.DB(), "metadata", append(append([]storage.Migration{}, Migrations...), identity.Migrations...)); err != nil {
		t.Fatal(err)
	}
	tenant := "python-publication-" + c.NewID()
	defer func() {
		for _, table := range []string{"af_meta_dependencies", "af_meta_outbox", "af_meta_publications", "af_meta_definitions", "af_meta_organizations", "af_meta_tenant_guards", "af_identity_tenants"} {
			if _, err := engine.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", tenant); err != nil {
				t.Error(err)
			}
		}
	}()
	var blockDelete atomic.Bool
	var executionImpact atomic.Int32
	var legacySavedQueryImpact atomic.Bool
	var savedQueryReply atomic.Value
	savedQueryReply.Store("")
	var recoveryStatus atomic.Value
	recoveryStatus.Store([]string(nil))
	var savedQueryReference, impactOverBudget, loseStorageResponse, storagePaused, storageUnavailable atomic.Bool
	data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/managed-storage-recovery") {
			status := recoveryStatus.Load().([]string)
			if status == nil {
				w.WriteHeader(404)
				return
			}
			for _, value := range status {
				w.Header().Add("X-Ontology-Storage-Status", value)
			}
			w.WriteHeader(204)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/execution-impact") {
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("p", 32) || r.Header.Get("X-Tenant-ID") != tenant {
				w.WriteHeader(401)
				return
			}
			switch executionImpact.Load() {
			case 1:
				writeJSON(w, 200, map[string]bool{"pending": true, "activeSchedule": false, "writeAdmissionFence": true, "draftAdmissionFence": true})
			case 2:
				writeJSON(w, 200, map[string]bool{})
			case 4:
				writeJSON(w, 200, map[string]bool{"pending": false, "activeSchedule": true, "writeAdmissionFence": true})
			case 5:
				writeJSON(w, 200, map[string]bool{"pending": false, "writeAdmissionFence": true})
			case 6:
				_, _ = w.Write([]byte(`{"pending":false,"activeSchedule":false} {}`))
			default:
				writeJSON(w, 200, map[string]bool{"pending": false, "activeSchedule": false, "writeAdmissionFence": executionImpact.Load() != 3, "draftAdmissionFence": true, "pendingReferencesChecked": executionImpact.Load() != 7})
			}
			return
		}
		if impactOverBudget.Load() && (strings.HasSuffix(r.URL.Path, "/managed-storage-lifecycle") || strings.HasSuffix(r.URL.Path, "/saved-query-impact")) {
			writeJSON(w, 422, c.Error{Code: "saved_query_impact_budget", Message: "internal details"})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/managed-storage-delete-check") {
			if blockDelete.Load() {
				writeJSON(w, 409, c.Error{Code: "definition_retained_records"})
			} else {
				w.WriteHeader(204)
			}
			return
		}
		if strings.HasSuffix(r.URL.Path, "/managed-storage-lifecycle") {
			if storageUnavailable.Load() {
				writeJSON(w, 409, c.Error{Code: "mapping_unavailable", Message: "internal physical table name"})
				return
			}
			var command c.ManagedLinkLifecycle
			if err := json.NewDecoder(r.Body).Decode(&command); err != nil {
				w.WriteHeader(400)
				return
			}
			if !command.Preview {
				storagePaused.Store(!command.Restore)
				if loseStorageResponse.Swap(false) {
					w.WriteHeader(502)
					return
				}
			}
			w.WriteHeader(204)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/saved-query-impact") {
			if body := savedQueryReply.Load().(string); body != "" {
				_, _ = w.Write([]byte(body))
				return
			}
			writeJSON(w, 200, c.SavedQueryDefinitionImpact{Referenced: savedQueryReference.Load(), EnumAdmissionChecked: !legacySavedQueryImpact.Load() && r.Header.Get("X-Ontology-Enum-Admission") == "final"})
			return
		}
		if r.URL.Path == "/internal/publications/prepare" || r.URL.Path == "/internal/publications/preview" {
			var input c.PrepareRequest
			_ = json.NewDecoder(r.Body).Decode(&input)
			status := "prepared"
			if strings.HasSuffix(r.URL.Path, "/preview") {
				status = "preview"
			}
			writeJSON(w, 200, c.PrepareResult{OperationID: input.OperationID, Status: status})
		} else {
			writeJSON(w, 200, map[string]string{"status": "ready"})
		}
	}))
	defer data.Close()
	config := Config{Engine: engine, DataURL: data.URL, ExecutionURL: data.URL, ServiceToken: strings.Repeat("p", 32), CallablePolicyReferences: identity.NewStore(engine.DB(), nil, ""), Authorizer: authorizerFunc(func(context.Context, c.Principal, c.AuthorizationRequest) (c.Decision, error) {
		return c.Decision{Allow: true}, nil
	})}
	api := NewHandler(config)
	request := func(method, path, etag string, body any, status int, out any) {
		t.Helper()
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(raw))
		r = r.WithContext(platform.WithPrincipal(r.Context(), c.Principal{TenantID: tenant, Subject: "author"}))
		if etag != "" {
			r.Header.Set("If-Match", etagHeader(etag))
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: HTTP %d want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	var category, group c.Organization
	request("POST", "/metadata/categories", "", map[string]string{"name": "Python验收"}, 201, &category)
	request("POST", "/metadata/groups", "", map[string]string{"name": "计算", "categoryId": category.ID}, 201, &group)
	create := func(definition c.Definition) c.CurrentDefinition {
		t.Helper()
		definition.ID, definition.TenantID, definition.CategoryID, definition.GroupID = "", "", category.ID, group.ID
		var record c.CurrentDefinition
		request("POST", "/metadata/definitions", "", definition, 201, &record)
		return record
	}
	publish := func(record c.CurrentDefinition, status int) {
		t.Helper()
		request("POST", "/metadata/definitions/"+record.Definition.ID+"/publish", record.ETag, nil, status, nil)
	}
	discardBody := executableAction()
	discardBody.Name = "discardable-draft"
	discard := create(discardBody)
	discardPath := "/metadata/definitions/" + discard.Definition.ID
	var draftOnlyError c.Error
	request("DELETE", discardPath+"/draft", discard.ETag, nil, 409, &draftOnlyError)
	if draftOnlyError.Code != "draft_requires_current" {
		t.Fatalf("unexpected unpublished draft blocker: %s", draftOnlyError.Code)
	}
	request("GET", discardPath+"/delete-preview", discard.ETag, nil, 204, nil)
	for _, attempt := range []struct{ method, suffix string }{{"GET", "/delete-preview"}, {"DELETE", ""}} {
		executionImpact.Store(5) // An older service confirms writes only.
		request(attempt.method, discardPath+attempt.suffix, discard.ETag, nil, 503, &draftOnlyError)
		if draftOnlyError.Code != "execution_impact_unavailable" {
			t.Fatalf("draft deletion accepted an unconfirmed admission check: %s", draftOnlyError.Code)
		}
		executionImpact.Store(1)
		request(attempt.method, discardPath+attempt.suffix, discard.ETag, nil, 409, &draftOnlyError)
		if draftOnlyError.Code != "definition_execution_in_use" {
			t.Fatalf("draft deletion ignored a pending invocation: %s", draftOnlyError.Code)
		}
	}
	executionImpact.Store(0)
	request("GET", discardPath+"/draft", "", nil, 200, nil)
	if _, err := engine.DB().Exec("UPDATE af_meta_tenant_guards SET publication_id=? WHERE tenant_id=?", c.NewID(), tenant); err != nil {
		t.Fatal(err)
	}
	var deletionError c.Error
	request("GET", discardPath+"/delete-preview", discard.ETag, nil, 409, &deletionError)
	if deletionError.Code != "publication_in_progress" {
		t.Fatalf("unexpected publication blocker: %+v", deletionError)
	}
	if _, err := engine.DB().Exec("UPDATE af_meta_tenant_guards SET publication_id='' WHERE tenant_id=?", tenant); err != nil {
		t.Fatal(err)
	}
	latePolicy, err := json.Marshal(c.PermissionPolicy{Rules: []c.PermissionRule{{Operation: "definition.read", ResourceID: discard.Definition.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.DB().Exec(`INSERT INTO af_identity_tenants
 (tenant_id,authorization_state,current_policy,draft_policy,policy_etag) VALUES (?,'state','{"rules":[]}',?,'etag')`, tenant, string(latePolicy)); err != nil {
		t.Fatal(err)
	}
	request("DELETE", discardPath, discard.ETag, nil, 409, &deletionError)
	if deletionError.Code != "definition_policy_in_use" {
		t.Fatalf("unexpected policy blocker: %+v", deletionError)
	}
	request("GET", discardPath+"/draft", "", nil, 200, nil)
	if _, err := engine.DB().Exec("DELETE FROM af_identity_tenants WHERE tenant_id=?", tenant); err != nil {
		t.Fatal(err)
	}
	request("DELETE", discardPath, "stale", nil, 412, nil)
	// Inject a failure after the deletion has cleared the draft in its transaction.
	trigger := "deletion_audit_" + strings.ReplaceAll(c.NewID(), "-", "")
	if _, err := engine.DB().Exec("CREATE TRIGGER " + trigger + " BEFORE INSERT ON af_meta_outbox FOR EACH ROW " +
		"BEGIN IF NEW.event_type='definition.deleted' AND NEW.object_id='" + discard.Definition.ID +
		"' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture deletion audit failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	defer engine.DB().Exec("DROP TRIGGER IF EXISTS " + trigger)
	request("DELETE", discardPath, discard.ETag, nil, 500, nil)
	var auditRollbackDraft c.CurrentDefinition
	request("GET", discardPath+"/draft", "", nil, 200, &auditRollbackDraft)
	if auditRollbackDraft.ETag != discard.ETag {
		t.Fatalf("audit failure changed draft ETag: %s", auditRollbackDraft.ETag)
	}
	if _, err := engine.DB().Exec("DROP TRIGGER " + trigger); err != nil {
		t.Fatal(err)
	}
	request("DELETE", discardPath, discard.ETag, nil, 204, nil)
	request("DELETE", discardPath, discard.ETag, nil, 204, nil)
	request("GET", discardPath+"/draft", "", nil, 404, nil)
	request("GET", discardPath+"/delete-preview", discard.ETag, nil, 404, nil)
	if _, err := engine.DB().Exec("UPDATE af_meta_tenant_guards SET publication_id=? WHERE tenant_id=?", c.NewID(), tenant); err != nil {
		t.Fatal(err)
	}
	request("GET", discardPath+"/delete-preview", discard.ETag, nil, 404, nil)
	if _, err := engine.DB().Exec("UPDATE af_meta_tenant_guards SET publication_id='' WHERE tenant_id=?", tenant); err != nil {
		t.Fatal(err)
	}
	request("PUT", discardPath+"/draft", discard.ETag, discard.Definition, 404, nil)
	reuseName := discard.Definition
	reuseName.ID = ""
	var reservedName c.Error
	request("POST", "/metadata/definitions", "", reuseName, 409, &reservedName)
	if reservedName.Code != "name_conflict" {
		t.Fatalf("deleted draft did not reserve its name: %+v", reservedName)
	}
	var audit []byte
	var deletedEvents int
	if err := engine.DB().QueryRow("SELECT COUNT(*), MAX(payload) FROM af_meta_outbox WHERE tenant_id=? AND event_type='definition.deleted' AND object_id=?", tenant, discard.Definition.ID).Scan(&deletedEvents, &audit); err != nil || deletedEvents != 1 {
		t.Fatalf("want one deletion audit event, got %d: %v", deletedEvents, err)
	}
	var auditFields map[string]string
	if err := json.Unmarshal(audit, &auditFields); err != nil || len(auditFields) != 3 ||
		auditFields["actor"] != "author" || auditFields["kind"] != string(discard.Definition.Kind) || auditFields["digest"] != discard.ETag {
		t.Fatalf("unexpected deletion audit fields: %+v, error: %v", auditFields, err)
	}
	function := create(executableFunction())
	publish(function, 200)
	functionPath := "/metadata/definitions/" + function.Definition.ID
	modifiedFunction := function.Definition
	modifiedFunction.Name += "草稿"
	var modifiedDraft c.CurrentDefinition
	request("PUT", functionPath+"/draft", function.ETag, modifiedFunction, 200, &modifiedDraft)
	if _, err := engine.DB().Exec("UPDATE af_meta_tenant_guards SET publication_id=? WHERE tenant_id=?", c.NewID(), tenant); err != nil {
		t.Fatal(err)
	}
	var discardError c.Error
	request("DELETE", functionPath+"/draft", modifiedDraft.ETag, nil, 409, &discardError)
	if discardError.Code != "publication_in_progress" {
		t.Fatalf("unexpected discard blocker: %s", discardError.Code)
	}
	if _, err := engine.DB().Exec("UPDATE af_meta_tenant_guards SET publication_id='' WHERE tenant_id=?", tenant); err != nil {
		t.Fatal(err)
	}
	discardTrigger := "discard_audit_" + strings.ReplaceAll(c.NewID(), "-", "")
	if _, err := engine.DB().Exec("CREATE TRIGGER " + discardTrigger + " BEFORE INSERT ON af_meta_outbox FOR EACH ROW " +
		"BEGIN IF NEW.event_type='definition.draft_discarded' AND NEW.object_id='" + function.Definition.ID +
		"' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture discard audit failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	defer engine.DB().Exec("DROP TRIGGER IF EXISTS " + discardTrigger)
	request("DELETE", functionPath+"/draft", modifiedDraft.ETag, nil, 500, nil)
	var survivingDraft c.CurrentDefinition
	request("GET", functionPath+"/draft", "", nil, 200, &survivingDraft)
	if survivingDraft.ETag != modifiedDraft.ETag || survivingDraft.Definition.Name != modifiedFunction.Name {
		t.Fatal("failed audit insert did not roll back the draft removal")
	}
	if _, err := engine.DB().Exec("DROP TRIGGER " + discardTrigger); err != nil {
		t.Fatal(err)
	}
	request("DELETE", functionPath+"/draft", modifiedDraft.ETag, nil, 204, nil)
	computeDefinition := executableFunction()
	computeDefinition.Name = "阶段计算函数"
	computeDefinition.Function.Input = nil
	compute := create(computeDefinition)
	computePath := "/metadata/definitions/" + compute.Definition.ID
	stageDefinition := lifecycleSchema()
	stageDefinition.ID, stageDefinition.TenantID = "", ""
	stageDefinition.CategoryID, stageDefinition.GroupID = category.ID, group.ID
	stageDefinition.Name = "阶段计算验收对象"
	stage := &stageDefinition.Schema.Lifecycle.Stages[1]
	stage.ComputeFunctionID = compute.Definition.ID
	request("POST", "/metadata/definitions", "", stageDefinition, 422, nil)
	publish(compute, 200)
	stage.ComputeFunctionID = c.NewID()
	request("POST", "/metadata/definitions", "", stageDefinition, 422, nil)
	stage.ComputeFunctionID = compute.Definition.ID
	stageSchema := create(stageDefinition)
	request("GET", computePath+"/disable-preview", compute.ETag, nil, 409, nil)
	publish(stageSchema, 200)
	request("POST", computePath+"/disable", compute.ETag, nil, 409, nil)

	lifecycleDefinition := validSchema()
	lifecycleDefinition.Name = "生命周期验收对象"
	lifecycleSchema := create(lifecycleDefinition)
	publish(lifecycleSchema, 200)
	schemaPath := "/metadata/definitions/" + lifecycleSchema.Definition.ID
	request("GET", schemaPath+"/disable-preview", lifecycleSchema.ETag, nil, 200, nil)
	var schemaState c.CurrentDefinition
	recoveryPath := schemaPath + "/storage-recovery?status=active"
	for _, headers := range [][]string{nil, {}, {"unknown"}, {"ready", "lifecycle_paused"}} {
		recoveryStatus.Store(headers)
		for _, method := range []string{"GET", "POST"} {
			request(method, recoveryPath, lifecycleSchema.ETag, nil, 503, nil)
		}
	}
	recoveryStatus.Store([]string{"lifecycle_paused"})
	request("GET", recoveryPath, lifecycleSchema.ETag, nil, 200, nil)
	request("POST", recoveryPath, lifecycleSchema.ETag, nil, 503, nil)
	recoveryStatus.Store([]string{"ready"})
	request("POST", recoveryPath, lifecycleSchema.ETag, nil, 200, &schemaState)
	if schemaState.Status != "active" || schemaState.ETag != lifecycleSchema.ETag {
		t.Fatal("storage recovery changed the current definition")
	}
	storageUnavailable.Store(true)
	var mappingFailure c.Error
	request("GET", schemaPath+"/disable-preview", lifecycleSchema.ETag, nil, 409, &mappingFailure)
	if mappingFailure.Code != "mapping_unavailable" || mappingFailure.Message != "定义存储未就绪或已改变" {
		t.Fatalf("unexpected mapping failure: %+v", mappingFailure)
	}
	storageUnavailable.Store(false)
	sourceID := c.NewID()
	mappedEndpoint := validSchema()
	mappedEndpoint.Name = "映射关系验收端点"
	mappedEndpoint.Schema.Mode = "db_2_schema"
	mappedEndpoint.Schema.StorageBinding = &c.StorageBinding{DataSourceID: sourceID, Table: "endpoint"}
	for i := range mappedEndpoint.Schema.Properties {
		mappedEndpoint.Schema.Properties[i].Mapping = &c.PropertyMapping{DataSourceID: sourceID, Column: "field_" + string(rune('a'+i))}
	}
	endpoint := create(mappedEndpoint)
	publish(endpoint, 200)
	link := create(c.Definition{Kind: c.KindLink, Name: "映射关系生命周期", Link: &c.Link{
		SourceSchemaID: endpoint.Definition.ID, TargetSchemaID: endpoint.Definition.ID,
		ForwardName: "后续", ReverseName: "此前", Cardinality: "N:M", OnDelete: "restrict",
		StorageBinding: &c.LinkStorageBinding{Mode: "junction", DataSourceID: sourceID, Table: "edges", SourceColumn: "from_id", TargetColumn: "to_id"},
	}})
	publish(link, 200)
	linkPath := "/metadata/definitions/" + link.Definition.ID
	request("GET", linkPath+"/disable-preview", link.ETag, nil, 200, nil)
	storageUnavailable.Store(true)
	request("POST", linkPath+"/disable", link.ETag, nil, 409, nil)
	storageUnavailable.Store(false)
	var linkState c.CurrentDefinition
	request("GET", linkPath, "", nil, 200, &linkState)
	if linkState.Status != "active" {
		t.Fatal("failed mapping check changed Link state")
	}
	request("POST", linkPath+"/disable", link.ETag, nil, 200, &linkState)
	if linkState.Status != disabledDefinition || !storagePaused.Load() {
		t.Fatal("mapped Link disable did not coordinate with Data")
	}
	request("POST", linkPath+"/restore", link.ETag, nil, 200, &linkState)
	if linkState.Status != "active" || storagePaused.Load() {
		t.Fatal("mapped Link restore did not reopen storage")
	}
	unbound := create(c.Definition{Kind: c.KindLink, Name: "仅定义关系生命周期", Link: &c.Link{
		SourceSchemaID: endpoint.Definition.ID, TargetSchemaID: endpoint.Definition.ID,
		ForwardName: "关联", ReverseName: "被关联", Cardinality: "N:M", OnDelete: "restrict",
	}})
	publish(unbound, 200)
	unboundPath := "/metadata/definitions/" + unbound.Definition.ID
	request("GET", unboundPath+"/disable-preview", unbound.ETag, nil, 200, nil)
	var unboundBlocker c.Error
	impactOverBudget.Store(true)
	request("POST", unboundPath+"/disable", unbound.ETag, nil, 422, &unboundBlocker)
	if unboundBlocker.Code != "saved_query_impact_budget" {
		t.Fatalf("incomplete Link impact check: %s", unboundBlocker.Code)
	}
	impactOverBudget.Store(false)
	savedQueryReference.Store(true)
	request("POST", unboundPath+"/disable", unbound.ETag, nil, 409, &unboundBlocker)
	if unboundBlocker.Code != "definition_saved_query_in_use" {
		t.Fatalf("saved reference failed to block disable: %s", unboundBlocker.Code)
	}
	savedQueryReference.Store(false)
	request("POST", unboundPath+"/disable", unbound.ETag, nil, 200, nil)
	request("GET", unboundPath+"/delete-preview", unbound.ETag, nil, 204, nil)
	savedQueryReference.Store(true)
	request("DELETE", unboundPath, unbound.ETag, nil, 409, &unboundBlocker)
	if unboundBlocker.Code != "definition_saved_query_in_use" {
		t.Fatalf("saved reference failed to block deletion: %s", unboundBlocker.Code)
	}
	savedQueryReference.Store(false)
	request("DELETE", unboundPath, unbound.ETag, nil, 204, nil)
	schemaPolicy, err := json.Marshal(c.PermissionPolicy{Rules: []c.PermissionRule{{Operation: "instance.read", ResourceID: lifecycleSchema.Definition.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	reference := &c.Expression{Op: "and", Args: []c.Expression{
		{Op: "eq", Field: "source-field", ValueRef: &c.PermissionValueRef{
			Source: "object", SchemaID: lifecycleSchema.Definition.ID,
		}},
	}}
	otherResource := c.NewID()
	policyWithReference := func(rule c.PermissionRule) string {
		t.Helper()
		body, err := json.Marshal(c.PermissionPolicy{Rules: []c.PermissionRule{rule}})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	rowReference := policyWithReference(c.PermissionRule{Operation: "instance.read", ResourceID: otherResource, RowFilter: reference})
	newRowReference := policyWithReference(c.PermissionRule{Operation: "instance.patch", ResourceID: otherResource, NewRowFilter: reference})
	for _, policy := range []struct{ current, draft any }{
		{string(schemaPolicy), nil},
		{`{"rules":[]}`, string(schemaPolicy)},
		{rowReference, nil},
		{`{"rules":[]}`, newRowReference},
	} {
		if _, err := engine.DB().Exec(`INSERT INTO af_identity_tenants
 (tenant_id,authorization_state,current_policy,draft_policy,policy_etag) VALUES (?,'state',?,?,'etag')
 ON DUPLICATE KEY UPDATE current_policy=VALUES(current_policy),draft_policy=VALUES(draft_policy)`,
			tenant, policy.current, policy.draft); err != nil {
			t.Fatal(err)
		}
		var failure c.Error
		request("GET", schemaPath+"/disable-preview", lifecycleSchema.ETag, nil, 409, &failure)
		if failure.Code != "definition_policy_in_use" {
			t.Fatalf("unexpected Schema policy blocker: %+v", failure)
		}
		request("POST", schemaPath+"/disable", lifecycleSchema.ETag, nil, 409, &failure)
		if failure.Code != "definition_policy_in_use" || storagePaused.Load() {
			t.Fatalf("Schema policy did not block storage pause: %+v", failure)
		}
	}
	if _, err := engine.DB().Exec("DELETE FROM af_identity_tenants WHERE tenant_id=?", tenant); err != nil {
		t.Fatal(err)
	}
	loseStorageResponse.Store(true)
	request("POST", schemaPath+"/disable", lifecycleSchema.ETag, nil, 503, nil)
	request("GET", schemaPath, "", nil, 200, &schemaState)
	if schemaState.Status != "active" || !storagePaused.Load() {
		t.Fatalf("unexpected state after losing pause acknowledgement: %s, paused=%t", schemaState.Status, storagePaused.Load())
	}
	request("POST", schemaPath+"/disable", lifecycleSchema.ETag, nil, 200, &schemaState)
	if schemaState.Status != "disabled" || schemaState.Definition.ID != lifecycleSchema.Definition.ID {
		t.Fatalf("unexpected disabled Schema: %+v", schemaState)
	}
	loseStorageResponse.Store(true)
	request("POST", schemaPath+"/restore", lifecycleSchema.ETag, nil, 503, nil)
	request("GET", schemaPath, "", nil, 200, &schemaState)
	if schemaState.Status != "disabled" || storagePaused.Load() {
		t.Fatalf("unexpected state after losing restore acknowledgement: %s, paused=%t", schemaState.Status, storagePaused.Load())
	}
	request("POST", schemaPath+"/restore", lifecycleSchema.ETag, nil, 200, &schemaState)
	if schemaState.Status != "active" {
		t.Fatalf("unexpected restored Schema: %+v", schemaState)
	}
	var events int
	if err := engine.DB().QueryRow("SELECT COUNT(*) FROM af_meta_outbox WHERE tenant_id=? AND object_id=? AND event_type IN ('definition.disabled','definition.restored')", tenant, lifecycleSchema.Definition.ID).Scan(&events); err != nil || events != 2 {
		t.Fatalf("lifecycle retry produced %d events, want 2: %v", events, err)
	}
	disposable := validSchema()
	disposable.Name = "disposable-schema"
	disposableSchema := create(disposable)
	publish(disposableSchema, 200)
	disposablePath := "/metadata/definitions/" + disposableSchema.Definition.ID
	request("POST", disposablePath+"/disable", disposableSchema.ETag, nil, 200, nil)
	request("GET", disposablePath+"/delete-preview", disposableSchema.ETag, nil, 204, nil)
	blockDelete.Store(true)
	var deletionBlocker c.Error
	request("DELETE", disposablePath, disposableSchema.ETag, nil, 409, &deletionBlocker)
	request("GET", disposablePath, "", nil, 200, &schemaState)
	if deletionBlocker.Code != "definition_retained_records" || schemaState.Status != disabledDefinition {
		t.Fatalf("unexpected blocked deletion: %+v, status=%s", deletionBlocker, schemaState.Status)
	}
	blockDelete.Store(false)
	request("DELETE", disposablePath, disposableSchema.ETag, nil, 204, nil)
	request("GET", disposablePath, "", nil, 404, nil)
	deletableEnum := create(c.Definition{Kind: c.KindEnum, Name: "待删除枚举", Enum: &c.Enum{Values: []c.EnumValue{{Code: "on", Label: "有效"}}}})
	publish(deletableEnum, 200)
	enumDeletePath := "/metadata/definitions/" + deletableEnum.Definition.ID
	checkEnum := func(scope string, status int) {
		t.Helper()
		body, _ := json.Marshal(c.SavedQueryEnumAdmission{EnumIDs: []string{deletableEnum.Definition.ID}})
		r := httptest.NewRequest("POST", "/internal/metadata/saved-query-enums", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+config.ServiceToken)
		r.Header.Set("X-Tenant-ID", scope)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("internal Enum check: got %d want %d", w.Code, status)
		}
	}
	request("POST", "/internal/metadata/saved-query-enums", "", c.SavedQueryEnumAdmission{EnumIDs: []string{deletableEnum.Definition.ID}}, 401, nil)
	checkEnum(tenant, 204)
	checkEnum(tenant+"-other", 409)
	request("DELETE", enumDeletePath, deletableEnum.ETag, nil, 409, nil)
	const clearImpact = `{"referenced":false,"enumAdmissionChecked":true}`
	invalidImpact := []string{clearImpact + " {}", clearImpact + strings.Repeat(" ", 1025-len(clearImpact))}
	for _, body := range invalidImpact {
		savedQueryReply.Store(body)
		request("GET", enumDeletePath+"/disable-preview", deletableEnum.ETag, nil, 503, nil)
		request("POST", enumDeletePath+"/disable", deletableEnum.ETag, nil, 503, nil)
		checkEnum(tenant, 204)
	}
	savedQueryReply.Store("")
	legacySavedQueryImpact.Store(true)
	request("GET", enumDeletePath+"/disable-preview", deletableEnum.ETag, nil, 200, nil)
	request("POST", enumDeletePath+"/disable", deletableEnum.ETag, nil, 503, nil)
	legacySavedQueryImpact.Store(false)
	request("POST", enumDeletePath+"/disable", deletableEnum.ETag, nil, 200, nil)
	checkEnum(tenant, 409)
	for _, body := range invalidImpact {
		savedQueryReply.Store(body)
		request("GET", enumDeletePath+"/delete-preview", deletableEnum.ETag, nil, 503, nil)
		request("DELETE", enumDeletePath, deletableEnum.ETag, nil, 503, nil)
	}
	savedQueryReply.Store("")
	legacySavedQueryImpact.Store(true)
	request("DELETE", enumDeletePath, deletableEnum.ETag, nil, 503, nil)
	legacySavedQueryImpact.Store(false)
	request("GET", enumDeletePath+"/delete-preview", deletableEnum.ETag, nil, 204, nil)
	request("POST", enumDeletePath+"/restore", deletableEnum.ETag, nil, 200, nil)
	var restoredDeletion c.Error
	request("DELETE", enumDeletePath, deletableEnum.ETag, nil, 409, &restoredDeletion)
	if restoredDeletion.Code != "unsupported_delete_state" {
		t.Fatalf("stale deletion preview bypassed current state check: %+v", restoredDeletion)
	}
	var restoredEnum c.CurrentDefinition
	request("GET", enumDeletePath, "", nil, 200, &restoredEnum)
	if restoredEnum.Status != "active" || restoredEnum.ETag != deletableEnum.ETag {
		t.Fatalf("rejected deletion changed restored Enum: %+v", restoredEnum)
	}
	request("POST", enumDeletePath+"/disable", deletableEnum.ETag, nil, 200, nil)
	setEnumPublicationStatus := func(status string) {
		t.Helper()
		if _, err := engine.DB().Exec("UPDATE af_meta_publications SET status=? WHERE tenant_id=? AND definition_id=?", status, tenant, deletableEnum.Definition.ID); err != nil {
			t.Fatal(err)
		}
	}
	setEnumPublicationStatus("committed")
	var unfinishedPublication c.Error
	request("DELETE", enumDeletePath, deletableEnum.ETag, nil, 409, &unfinishedPublication)
	if unfinishedPublication.Code != "definition_publication_exists" {
		t.Fatalf("unexpected publication blocker: %+v", unfinishedPublication)
	}
	setEnumPublicationStatus("succeeded")
	savedQueryReference.Store(true)
	var enumDeleteError c.Error
	request("DELETE", enumDeletePath, deletableEnum.ETag, nil, 409, &enumDeleteError)
	if enumDeleteError.Code != "definition_saved_query_in_use" {
		t.Fatalf("unexpected Enum deletion blocker: %+v", enumDeleteError)
	}
	savedQueryReference.Store(false)
	request("DELETE", enumDeletePath, deletableEnum.ETag, nil, 204, nil)
	request("DELETE", enumDeletePath, deletableEnum.ETag, nil, 204, nil)
	request("GET", enumDeletePath, "", nil, 404, nil)
	for _, definition := range []c.Definition{
		{Kind: c.KindAction, Name: "Disposable Action", Action: &c.Callable{SideEffects: "none"}},
		{Kind: c.KindFunction, Name: "Disposable Function", Function: &c.Callable{SideEffects: "none"}},
	} {
		item := create(definition)
		publish(item, 200)
		path := "/metadata/definitions/" + item.Definition.ID
		request("DELETE", path, item.ETag, nil, 409, nil)
		executionImpact.Store(5)
		request("GET", path+"/disable-preview", item.ETag, nil, 503, nil)
		executionImpact.Store(6)
		request("POST", path+"/disable", item.ETag, nil, 503, nil)
		executionImpact.Store(4)
		var scheduled c.Error
		request("POST", path+"/disable", item.ETag, nil, 409, &scheduled)
		if scheduled.Code != "definition_schedule_in_use" {
			t.Fatalf("unexpected schedule blocker: %s", scheduled.Code)
		}
		executionImpact.Store(1) // Pure computations already running may finish after disable.
		request("POST", path+"/disable", item.ETag, nil, 200, nil)
		executionImpact.Store(0)
		request("GET", path+"/delete-preview", item.ETag, nil, 204, nil)
		executionImpact.Store(4)
		request("DELETE", path, item.ETag, nil, 409, &scheduled)
		if scheduled.Code != "definition_schedule_in_use" {
			t.Fatal("active schedule was not rechecked on deletion")
		}
		executionImpact.Store(1)
		var blocked c.Error
		request("DELETE", path, item.ETag, nil, 409, &blocked)
		if blocked.Code != "definition_execution_in_use" {
			t.Fatalf("unexpected execution blocker: %s", blocked.Code)
		}
		executionImpact.Store(2)
		request("DELETE", path, item.ETag, nil, 503, nil)
		executionImpact.Store(7) // Earlier replicas can only confirm matching JSON paths.
		request("GET", path+"/delete-preview", item.ETag, nil, 503, nil)
		request("DELETE", path, item.ETag, nil, 503, nil)
		executionImpact.Store(0)
		request("DELETE", path, item.ETag, nil, 204, nil)
		request("DELETE", path, item.ETag, nil, 204, nil)
		request("POST", path+"/restore", item.ETag, nil, 404, nil)
	}
	request("POST", enumDeletePath+"/restore", deletableEnum.ETag, nil, 404, nil)
	request("POST", enumDeletePath+"/publish", deletableEnum.ETag, nil, 404, nil)
	declaration := create(c.Definition{Kind: c.KindFunction, Name: "External write declaration", Function: &c.Callable{SideEffects: "externalWrite"}})
	publish(declaration, 200)
	declarationPath := "/metadata/definitions/" + declaration.Definition.ID
	executionImpact.Store(5) // Execution has not confirmed locking trial admission.
	request("GET", declarationPath+"/disable-preview", declaration.ETag, nil, 503, nil)
	request("POST", declarationPath+"/disable", declaration.ETag, nil, 503, nil)
	executionImpact.Store(0)
	request("POST", declarationPath+"/disable", declaration.ETag, nil, 200, nil)
	request("GET", declarationPath+"/delete-preview", declaration.ETag, nil, 204, nil)
	executionImpact.Store(5)
	request("DELETE", declarationPath, declaration.ETag, nil, 503, nil)
	executionImpact.Store(1)
	request("DELETE", declarationPath, declaration.ETag, nil, 409, nil)
	executionImpact.Store(0)
	request("DELETE", declarationPath, declaration.ETag, nil, 204, nil)
	writeTarget := validSchema()
	writeTarget.Name = "Write lifecycle target"
	writeSchema := create(writeTarget)
	publish(writeSchema, 200)
	for _, definition := range []c.Definition{executableAction(), executableFunction()} {
		definition.Name = "Write lifecycle " + string(definition.Kind)
		callable := callableBody(definition)
		callable.SideEffects = "dataWrite"
		callable.DataWrite = []c.DataWriteCapability{{SchemaID: writeSchema.Definition.ID, Operations: []string{"create"}}}
		item := create(definition)
		publish(item, 200)
		path := "/metadata/definitions/" + item.Definition.ID
		request("GET", path+"/disable-preview", item.ETag, nil, 200, nil)
		executionImpact.Store(1)
		var blocked c.Error
		request("POST", path+"/disable", item.ETag, nil, 409, &blocked)
		if blocked.Code != "definition_execution_in_use" {
			t.Fatalf("unexpected write execution blocker: %s", blocked.Code)
		}
		executionImpact.Store(3)
		request("POST", path+"/disable", item.ETag, nil, 503, nil)
		executionImpact.Store(0)
		request("POST", path+"/disable", item.ETag, nil, 200, nil)
		request("GET", path+"/delete-preview", item.ETag, nil, 204, nil)
		request("GET", path+"/restore-preview", item.ETag, nil, 200, nil)
		request("POST", path+"/restore", item.ETag, nil, 200, nil)
		t.Run(string(definition.Kind)+" admission waits for lifecycle row", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			tx, err := engine.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, "UPDATE af_meta_definitions SET status='disabled' WHERE tenant_id=? AND id=?", tenant, item.Definition.ID); err != nil {
				t.Fatal(err)
			}
			response := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				r := httptest.NewRequestWithContext(ctx, "GET", path, nil)
				r.Header.Set("Authorization", "Bearer "+config.ServiceToken)
				r.Header.Set("X-Tenant-ID", tenant)
				r.Header.Set("X-Ontology-Callable-Admission", "1")
				w := httptest.NewRecorder()
				api.ServeHTTP(w, r)
				response <- w
			}()
			select {
			case <-response:
				t.Fatal("admission did not wait for definition transaction")
			case <-time.After(100 * time.Millisecond):
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			select {
			case w := <-response:
				var observed c.CurrentDefinition
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &observed) != nil || observed.Status != "disabled" {
					t.Fatalf("admission did not observe the committed disabled state: HTTP %d", w.Code)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
		request("GET", path+"/delete-preview", item.ETag, nil, 204, nil)
		executionImpact.Store(1)
		request("DELETE", path, item.ETag, nil, 409, &blocked)
		if blocked.Code != "definition_execution_in_use" {
			t.Fatalf("unexpected write deletion blocker: %s", blocked.Code)
		}
		executionImpact.Store(3)
		request("DELETE", path, item.ETag, nil, 503, nil)
		executionImpact.Store(0)
		request("DELETE", path, item.ETag, nil, 204, nil)
		request("DELETE", path, item.ETag, nil, 204, nil)
		request("POST", path+"/restore", item.ETag, nil, 404, nil)
	}
	enum := create(c.Definition{Kind: c.KindEnum, Name: "验收枚举", Enum: &c.Enum{Values: []c.EnumValue{{Code: "in", Label: "有效"}}}})
	publish(enum, 200)
	enumPath := "/metadata/definitions/" + enum.Definition.ID
	request("GET", enumPath+"/disable-preview", enum.ETag, nil, 200, nil)
	var blocked c.Error
	impactOverBudget.Store(true)
	for _, target := range []struct{ path, etag string }{{schemaPath, lifecycleSchema.ETag}, {enumPath, enum.ETag}} {
		request("GET", target.path+"/disable-preview", target.etag, nil, 422, &blocked)
		if blocked.Code != "saved_query_impact_budget" || blocked.Message == "internal details" {
			t.Fatalf("unexpected preview failure: %+v", blocked)
		}
		request("POST", target.path+"/disable", target.etag, nil, 422, &blocked)
		if blocked.Code != "saved_query_impact_budget" {
			t.Fatalf("unexpected disable failure: %+v", blocked)
		}
		var state c.CurrentDefinition
		request("GET", target.path, "", nil, 200, &state)
		if state.Status != "active" {
			t.Fatalf("failed disable changed state: %+v", state)
		}
	}
	impactOverBudget.Store(false)
	reader := executableAction()
	reader.ID, reader.TenantID = "", ""
	reader.CategoryID, reader.GroupID = category.ID, group.ID
	reader.Name = "读取生命周期对象"
	reader.Action.Input[0].DataType = "uuid"
	reader.Action.TargetSchemaIDs = []string{lifecycleSchema.Definition.ID}
	reader.Action.RecordRead = &c.ActionRecordRead{SchemaID: lifecycleSchema.Definition.ID, InstanceInputID: reader.Action.Input[0].ID, FieldIDs: []string{"missing"}}
	var readError c.Error
	request("POST", "/metadata/definitions", "", reader, 422, &readError)
	if readError.Code != "invalid_record_read" {
		t.Fatalf("unexpected draft read error: %+v", readError)
	}
	reader.Action.RecordRead.FieldIDs = []string{lifecycleSchema.Definition.Schema.Properties[0].ID}
	readDraft := create(reader)
	fnReader := *reader.Action
	fnReader.TargetSchemaIDs = nil
	fnReader.Input = append([]c.Property(nil), reader.Action.Input...)
	fnReader.Input[0].ID = "function-input"
	fnRead := *reader.Action.RecordRead
	fnRead.InstanceInputID = fnReader.Input[0].ID
	fnReader.RecordRead = &fnRead
	fnDraft := create(c.Definition{Kind: c.KindFunction, CategoryID: category.ID, GroupID: group.ID, Name: "读取生命周期函数", Function: &fnReader})
	request("POST", schemaPath+"/disable", lifecycleSchema.ETag, nil, 409, &readError)
	if readError.Code != "definition_in_use" {
		t.Fatalf("saved read draft did not block disable: %+v", readError)
	}
	retirement := lifecycleSchema.Definition
	retiringSchema := *retirement.Schema
	retiringSchema.Properties = append([]c.Property(nil), retiringSchema.Properties...)
	retiringSchema.Properties[0].Deprecated = true
	retirement.Schema = &retiringSchema
	var retireDraft c.CurrentDefinition
	request("PUT", schemaPath+"/draft", lifecycleSchema.ETag, retirement, 200, &retireDraft)
	var retirementPreview c.PrepareResult
	assertRetirementBlocked := func() {
		t.Helper()
		request("POST", schemaPath+"/publish", retireDraft.ETag, nil, 422, &readError)
		if readError.Code != "field_retirement_blocked" {
			t.Fatalf("unexpected retirement error: %+v", readError)
		}
		request("POST", schemaPath+"/preview", "", nil, 200, &retirementPreview)
		impact := retirementPreview.FieldRetirement
		if len(impact) != 1 || impact[0].FieldID != retiringSchema.Properties[0].ID || !impact[0].ActionRecordRead || !impact[0].FunctionRecordRead {
			t.Fatalf("unexpected callable retirement impact: %+v", impact)
		}
	}
	assertRetirementBlocked()
	reader = readDraft.Definition
	reader.Action.RecordRead.FieldIDs = []string{"missing"}
	request("PUT", "/metadata/definitions/"+reader.ID+"/draft", readDraft.ETag, reader, 422, &readError)
	if readError.Code != "invalid_record_read" {
		t.Fatalf("unexpected draft update read error: %+v", readError)
	}
	publish(readDraft, 200)
	publish(fnDraft, 200)
	bound := *readDraft.Definition.Action
	bound.FunctionID, bound.Runtime, bound.RecordRead = fnDraft.Definition.ID, nil, nil
	boundDraft := create(c.Definition{Kind: c.KindAction, Name: "缺少读取声明的绑定", CategoryID: category.ID, GroupID: group.ID, Action: &bound})
	publish(boundDraft, 422)
	assertRetirementBlocked()
	policyField := c.PermissionRule{Operation: "instance.read", ResourceID: retirement.ID, ReadFields: []string{retiringSchema.Properties[0].ID}}
	policyJSON, _ := json.Marshal(c.PermissionPolicy{Rules: []c.PermissionRule{policyField}})
	if _, err := engine.DB().Exec(`INSERT INTO af_identity_tenants
 (tenant_id,authorization_state,current_policy,draft_policy,policy_etag) VALUES (?,'state','{"rules":[]}',?,'etag')
 ON DUPLICATE KEY UPDATE draft_policy=VALUES(draft_policy)`, tenant, string(policyJSON)); err != nil {
		t.Fatal(err)
	}
	assertRetirementBlocked()
	if !retirementPreview.FieldRetirement[0].PermissionPolicy {
		t.Fatalf("policy impact missing: %+v", retirementPreview)
	}
	if _, err := engine.DB().Exec("UPDATE af_identity_tenants SET draft_policy=NULL WHERE tenant_id=?", tenant); err != nil {
		t.Fatal(err)
	}
	savedQueryReference.Store(true)
	request("POST", enumPath+"/disable", enum.ETag, nil, 409, &blocked)
	if blocked.Code != "definition_saved_query_in_use" {
		t.Fatalf("saved query did not block enum disable: %+v", blocked)
	}
	savedQueryReference.Store(false)
	var enumState c.CurrentDefinition
	request("POST", enumPath+"/disable", enum.ETag, nil, 200, &enumState)
	if enumState.Status != disabledDefinition || enumState.Definition.ID != enum.Definition.ID {
		t.Fatalf("enum did not retain identity: %+v", enumState)
	}
	enumUser := executableFunction()
	enumUser.ID, enumUser.TenantID = "", ""
	enumUser.Name = "草稿引用枚举"
	enumUser.Function.Input = []c.Property{{Name: "状态", DataType: "string", EnumID: enum.Definition.ID}}
	enumUser.CategoryID, enumUser.GroupID = category.ID, group.ID
	request("POST", "/metadata/definitions", "", enumUser, 422, &blocked)
	if blocked.Code != "invalid_enum_reference" {
		t.Fatalf("disabled enum accepted as a new reference: %+v", blocked)
	}
	request("POST", enumPath+"/restore", enum.ETag, nil, 200, &enumState)
	if enumState.Status != "active" {
		t.Fatalf("enum did not restore: %+v", enumState)
	}
	enumUserDraft := create(enumUser)
	request("POST", enumPath+"/disable", enum.ETag, nil, 409, &blocked)
	if blocked.Code != "definition_in_use" {
		t.Fatalf("draft did not block enum disable: %+v", blocked)
	}
	publish(enumUserDraft, 200)
	request("GET", enumPath+"/disable-preview", enum.ETag, nil, 409, &blocked)
	if blocked.Code != "definition_in_use" {
		t.Fatalf("current definition did not block enum disable: %+v", blocked)
	}
	var capabilities map[string]any
	request("GET", "/metadata/capabilities", "", nil, 200, &capabilities)
	if capabilities["unpublishedDraftDelete"] != true || capabilities["delete"] != false {
		t.Fatalf("unexpected deletion capabilities: %+v", capabilities)
	}
	withoutPolicy := config
	withoutPolicy.CallablePolicyReferences = nil
	api = NewHandler(withoutPolicy)
	request("GET", "/metadata/capabilities", "", nil, 200, &capabilities)
	if capabilities["unpublishedDraftDelete"] != false {
		t.Fatalf("unconfigured deletion advertised: %+v", capabilities)
	}
	for _, op := range []struct{ method, suffix string }{{"GET", "/disable-preview"}, {"POST", "/disable"}} {
		request(op.method, functionPath+op.suffix, function.ETag, nil, 503, &blocked)
		if blocked.Code != "policy_impact_unavailable" {
			t.Fatalf("unexpected policy availability error: %+v", blocked)
		}
	}
	api = NewHandler(config)
	request("GET", functionPath+"/disable-preview", function.ETag, nil, 200, nil)
	actionDefinition := executableFunction()
	actionDefinition.Kind, actionDefinition.Name, actionDefinition.Action, actionDefinition.Function = c.KindAction, "调用Python", actionDefinition.Function, nil
	actionDefinition.Action.Runtime, actionDefinition.Action.FunctionID = nil, function.Definition.ID
	actionDefinition.Action.Input[0].ID, actionDefinition.Action.Output[0].ID = "action-in", "action-out"
	actionDefinition.ID, actionDefinition.TenantID = "", ""
	actionDefinition.CategoryID, actionDefinition.GroupID = category.ID, group.ID
	draftBody := executableAction()
	draftBody.Name = "待编辑的独立动作"
	draftAction := create(draftBody)
	draftPath := "/metadata/definitions/" + draftAction.Definition.ID + "/draft"
	request("POST", functionPath+"/disable", function.ETag, nil, 200, nil)
	request("POST", "/metadata/definitions", "", actionDefinition, 422, &blocked)
	if blocked.Code != "invalid_dependency" {
		t.Fatalf("new draft accepted or disclosed a disabled Function: %+v", blocked)
	}
	edit := actionDefinition
	edit.ID = draftAction.Definition.ID
	request("PUT", draftPath, draftAction.ETag, edit, 422, &blocked)
	if blocked.Code != "invalid_dependency" {
		t.Fatalf("draft update accepted or disclosed a disabled Function: %+v", blocked)
	}
	var retainedDraft c.CurrentDefinition
	request("GET", draftPath, "", nil, 200, &retainedDraft)
	if retainedDraft.ETag != draftAction.ETag || retainedDraft.Definition.Action.FunctionID != "" {
		t.Fatalf("rejected edit changed the draft: %+v", retainedDraft)
	}
	request("POST", functionPath+"/restore", function.ETag, nil, 200, nil)
	action := create(actionDefinition)
	request("POST", functionPath+"/disable", function.ETag, nil, 409, nil)
	request("GET", functionPath+"/disable-preview", function.ETag, nil, 409, nil)
	publish(action, 200)
	request("GET", functionPath+"/disable-preview", function.ETag, nil, 409, nil)
	request("POST", functionPath+"/disable", function.ETag, nil, 409, nil)
	inlineDefinition := executableAction()
	inlineDefinition.Name = "独立Python动作"
	inline := create(inlineDefinition)
	publish(inline, 200)
	inlinePath := "/metadata/definitions/" + inline.Definition.ID
	request("POST", inlinePath+"/disable", "", nil, 428, nil)
	request("POST", inlinePath+"/disable", "stale", nil, 412, nil)
	var lifecycle c.CurrentDefinition
	var preview c.CallableLifecyclePreview
	request("GET", inlinePath+"/disable-preview", "stale", nil, 412, nil)
	request("GET", inlinePath+"/disable-preview", inline.ETag, nil, 200, &preview)
	request("GET", inlinePath, "", nil, 200, &lifecycle)
	if preview.DefinitionID != inline.Definition.ID || preview.TargetStatus != disabledDefinition || lifecycle.Status != "active" {
		t.Fatalf("disable preview changed current state: preview=%+v state=%s", preview, lifecycle.Status)
	}
	policy, _ := json.Marshal(c.PermissionPolicy{Rules: []c.PermissionRule{{Operation: "action.invoke", ResourceID: inline.Definition.ID}}})
	setPolicy := func(current string, draft any) {
		t.Helper()
		_, err := engine.DB().Exec(`INSERT INTO af_identity_tenants (tenant_id,authorization_state,current_policy,draft_policy,policy_etag)
 VALUES (?,'state',?,?,'etag') ON DUPLICATE KEY UPDATE current_policy=VALUES(current_policy),draft_policy=VALUES(draft_policy)`, tenant, current, draft)
		if err != nil {
			t.Fatal(err)
		}
	}
	const emptyPolicy = `{"rules":[]}`
	for _, policies := range []struct {
		current string
		draft   any
	}{{string(policy), nil}, {emptyPolicy, string(policy)}} {
		setPolicy(policies.current, policies.draft)
		var failure c.Error
		request("GET", inlinePath+"/disable-preview", inline.ETag, nil, 409, &failure)
		if failure.Code != "definition_policy_in_use" {
			t.Fatalf("unexpected blocker: %+v", failure)
		}
		request("POST", inlinePath+"/disable", inline.ETag, nil, 409, nil)
	}
	setPolicy(emptyPolicy, nil)
	request("POST", inlinePath+"/disable", inline.ETag, nil, 200, &lifecycle)
	if lifecycle.Status != disabledDefinition || lifecycle.Definition.ID != inline.Definition.ID {
		t.Fatalf("disabled callable was not retained: %+v", lifecycle)
	}
	request("POST", inlinePath+"/disable", inline.ETag, nil, 200, nil)
	request("GET", inlinePath, "", nil, 200, &lifecycle)
	if lifecycle.Status != disabledDefinition {
		t.Fatal("current definition did not expose paused state")
	}
	request("PUT", inlinePath+"/draft", inline.ETag, inline.Definition, 409, nil)
	request("POST", inlinePath+"/publish", inline.ETag, nil, 409, nil)
	request("GET", inlinePath+"/restore-preview", inline.ETag, nil, 200, &preview)
	request("GET", inlinePath, "", nil, 200, &lifecycle)
	if preview.TargetStatus != "active" || lifecycle.Status != disabledDefinition {
		t.Fatal("restore preview changed current state")
	}
	request("POST", inlinePath+"/restore", inline.ETag, nil, 200, &lifecycle)
	if lifecycle.Status != "active" || lifecycle.Definition.ID != inline.Definition.ID {
		t.Fatalf("restored callable lost its identity: %+v", lifecycle)
	}
	originalSource := inline.Definition.Action.Runtime.Source
	inline.Definition.Action.TestCases = []c.CallableTestCase{{ID: "uppercase-sample", Name: "大写样例", Input: map[string]json.RawMessage{inline.Definition.Action.Input[0].ID: json.RawMessage(`"hello"`)}}}
	inline.Definition.Action.Runtime.Source = "def main(inputs):\n    return {'结果': inputs['文本'].upper()}\n"
	var inlineUpdate, inlineCurrent c.CurrentDefinition
	request("PUT", "/metadata/definitions/"+inline.Definition.ID+"/draft", inline.ETag, inline.Definition, 200, &inlineUpdate)
	request("GET", "/metadata/definitions/"+inline.Definition.ID, "", nil, 200, &inlineCurrent)
	if inlineCurrent.Definition.Action.Runtime.Source != originalSource {
		t.Fatal("unpublished Action code replaced current source")
	}
	publish(inlineUpdate, 200)
	request("GET", "/metadata/definitions/"+inline.Definition.ID, "", nil, 200, &inlineCurrent)
	if inlineCurrent.Definition.Action.Runtime.Source != inlineUpdate.Definition.Action.Runtime.Source {
		t.Fatal("published Action code did not become current")
	}
	if len(inlineCurrent.Definition.Action.TestCases) != 1 || string(inlineCurrent.Definition.Action.TestCases[0].Input[inlineCurrent.Definition.Action.Input[0].ID]) != `"hello"` {
		t.Fatal("saved/published sample lost stable parameter binding")
	}
	// Samples can change through the regular draft flow without a structural migration.
	inlineCurrent.Definition.Action.TestCases[0].Name = "改名样例"
	request("PUT", "/metadata/definitions/"+inline.Definition.ID+"/draft", inlineCurrent.ETag, inlineCurrent.Definition, 200, &inlineUpdate)
	publish(inlineUpdate, 200)
	request("GET", "/metadata/definitions/"+inline.Definition.ID, "", nil, 200, &inlineCurrent)
	if inlineCurrent.Definition.Action.TestCases[0].Name != "改名样例" {
		t.Fatal("sample metadata update did not publish")
	}
	inlineCurrent.Definition.Action.Runtime, inlineCurrent.Definition.Action.FunctionID = nil, function.Definition.ID
	request("PUT", "/metadata/definitions/"+inline.Definition.ID+"/draft", inlineCurrent.ETag, inlineCurrent.Definition, 200, &inlineUpdate)
	publish(inlineUpdate, 422)
	// Signature mismatches are rejected before a publication operation starts.
	bad := actionDefinition
	bad.Name = "错误签名"
	bad.Action = &c.Callable{FunctionID: function.Definition.ID, SideEffects: "none"}
	badAction := create(bad)
	publish(badAction, 422)
	var update c.CurrentDefinition
	function.Definition.Function.Runtime.Source = "def main(inputs):\n    return {'结果': inputs['文本'].upper()}\n"
	request("PUT", "/metadata/definitions/"+function.Definition.ID+"/draft", function.ETag, function.Definition, 200, &update)
	publish(update, 200)
	var current c.CurrentDefinition
	request("GET", "/metadata/definitions/"+function.Definition.ID, "", nil, 200, &current)
	if current.Definition.Function.Runtime.Source != update.Definition.Function.Runtime.Source {
		t.Fatal("new code did not become current")
	}
	// Parameter display changes cannot invalidate an already published Action.
	current.Definition.Function.Input[0].Name = "改名后的参数"
	request("PUT", "/metadata/definitions/"+current.Definition.ID+"/draft", current.ETag, current.Definition, 200, &update)
	publish(update, 422)
	request("GET", "/metadata/definitions/"+function.Definition.ID, "", nil, 200, &current)
	if current.Definition.Function.Input[0].Name != "文本" {
		t.Fatal("rejected binding change replaced current definition")
	}
	// A same-ID reference cannot borrow the other tenant's implementation.
	foreign := actionDefinition
	foreign.Name = "不存在的函数"
	foreign.Action = &c.Callable{FunctionID: c.NewID(), SideEffects: "none"}
	request("POST", "/metadata/definitions", "", foreign, 422, &blocked)
	if blocked.Code != "invalid_dependency" {
		t.Fatalf("unexpected missing Function error: %+v", blocked)
	}
	// Declared writes must resolve a current same-tenant Schema even in drafts.
	schemaDefinition := validSchema()
	schemaDefinition.Name = "事务写入对象"
	schema := create(schemaDefinition)
	publish(schema, 200)
	writerDefinition := writingFunction()
	writerDefinition.Name = "事务写入函数"
	writerDefinition.Function.DataWrite = []c.DataWriteCapability{{SchemaID: schema.Definition.ID, Operations: []string{"update", "create"}}}
	writer := create(writerDefinition)
	publish(writer, 200)
	writerActionDefinition := writer.Definition
	writerActionDefinition.ID, writerActionDefinition.TenantID = "", ""
	writerActionBody := *writer.Definition.Function
	writerActionDefinition.Kind, writerActionDefinition.Action, writerActionDefinition.Function = c.KindAction, &writerActionBody, nil
	writerActionDefinition.Name = "事务绑定动作"
	writerActionDefinition.Action.FunctionID, writerActionDefinition.Action.Runtime = writer.Definition.ID, nil
	writerAction := create(writerActionDefinition)
	publish(writerAction, 200)
	writer.Definition.Function.Runtime.Source += "\n# new write implementation"
	var writerDraft c.CurrentDefinition
	request("PUT", "/metadata/definitions/"+writer.Definition.ID+"/draft", writer.ETag, writer.Definition, 200, &writerDraft)
	publish(writerDraft, 200)
	for _, ref := range []string{function.Definition.ID, c.NewID()} {
		candidate := writingFunction()
		candidate.ID, candidate.TenantID, candidate.CategoryID, candidate.GroupID, candidate.Name = "", "", category.ID, group.ID, "非法写入引用"
		candidate.Function.DataWrite = []c.DataWriteCapability{{SchemaID: ref, Operations: []string{"create"}}}
		request("POST", "/metadata/definitions", "", candidate, 422, nil)
	}
}
