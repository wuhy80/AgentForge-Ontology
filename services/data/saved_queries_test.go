package data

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
)

func TestSavedQueryParameterBindingPreservesExactValuesAndRejectsAmbiguity(t *testing.T) {
	property := c.Property{ID: "amount-id", Name: "金额", DataType: "decimal", Precision: 20, Scale: 4, Nullable: true}
	schema := &c.Schema{Properties: []c.Property{property}}
	input := c.SavedQueryInput{Query: c.QuerySpec{Select: []string{property.ID}, Where: &c.Expression{Op: "eq", Field: property.ID, Parameter: "amount"}}, Parameters: []c.SavedQueryParameter{declarationForProperty("amount", property, false)}}
	copy, _ := cloneSavedInput(input)
	if _, err := savedParameterFields(&copy.Query, schema, copy.Parameters, map[string]json.RawMessage{"amount": raw("9007199254740993.0001")}, false); err != nil || string(copy.Query.Where.Value) != `"9007199254740993.0001"` || copy.Query.Where.Parameter != "" {
		t.Fatalf("exact decimal binding failed: %v", err)
	}
	if input.Query.Where.Parameter != "amount" || len(input.Query.Where.Value) != 0 {
		t.Fatal("execution mutated the persisted placeholder")
	}
	for _, name := range []string{"missing", "unused", "number", "null", "mixed", "name", "type", "duplicate", "value-ref", "logical"} {
		t.Run(name, func(t *testing.T) {
			candidate, _ := cloneSavedInput(input)
			values := map[string]json.RawMessage{"amount": raw("1.0000")}
			switch name {
			case "missing":
				delete(values, "amount")
			case "unused":
				values["extra"] = raw("1.0000")
			case "number":
				values["amount"] = json.RawMessage("9007199254740993")
			case "null":
				values["amount"] = json.RawMessage("null")
			case "mixed":
				candidate.Query.Where.Value = raw("1.0000")
			case "name":
				candidate.Query.Where.Field = property.Name
			case "type":
				candidate.Parameters[0].Precision = 19
			case "duplicate":
				candidate.Parameters = append(candidate.Parameters, candidate.Parameters[0])
			case "value-ref":
				candidate.Query.Where.ValueRef = &c.PermissionValueRef{}
			case "logical":
				candidate.Query.Where.Op = "and"
			}
			if _, err := savedParameterFields(&candidate.Query, schema, candidate.Parameters, values, false); err == nil {
				t.Fatal("ambiguous or invalid parameter accepted")
			}
		})
	}
	array := input
	array.Query.Where = &c.Expression{Op: "in", Field: property.ID, Parameter: "amounts"}
	array.Parameters = []c.SavedQueryParameter{declarationForProperty("amounts", property, true)}
	if _, err := savedParameterFields(&array.Query, schema, array.Parameters, map[string]json.RawMessage{"amounts": json.RawMessage(`["9007199254740993.0001",null]`)}, false); err != nil {
		t.Fatal("typed collection including nullable item rejected", err)
	}
}

type savedQueriesFixture struct {
	*mappedIntegrationFixture
	definition c.Definition
	input      c.SavedQueryInput
}

func newSavedQueriesFixture(t *testing.T) *savedQueriesFixture {
	t.Helper()
	f, definition, _ := enumDataFixture(t)
	t.Cleanup(func() {
		for _, table := range []string{"af_data_saved_queries", "af_data_saved_query_owners"} {
			_, _ = f.engine.DB().ExecContext(context.Background(), "DELETE FROM "+quote(table)+" WHERE tenant_id IN (?,?)", f.tenant, f.tenant+"-other")
		}
	})
	status := definition.Schema.Properties[0]
	input := c.SavedQueryInput{Name: "我的状态查询", Source: c.SavedQuerySource{Kind: "visual"}, Query: c.QuerySpec{From: c.Source{SchemaID: definition.ID}, Select: []string{status.ID}, Where: &c.Expression{Op: "eq", Field: status.ID, Parameter: "state"}, Page: c.Page{Limit: 1}}, Parameters: []c.SavedQueryParameter{declarationForProperty("state", status, false)}}
	return &savedQueriesFixture{mappedIntegrationFixture: f, definition: definition, input: input}
}

func (f *savedQueriesFixture) call(method, path, tenant, user, etag string, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	encoded, _ := json.Marshal(body)
	r := httptest.NewRequest(method, "http://example.com"+path, bytes.NewReader(encoded))
	r.Header.Set("Origin", "http://example.com")
	r.Header.Set("X-CSRF-Token", strings.Repeat("b", 64))
	r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: strings.Repeat("a", 64)})
	ctx := platform.WithPrincipal(f.ctx, c.Principal{TenantID: tenant, Subject: user})
	ctx = platform.WithSessionUser(ctx, c.User{TenantID: tenant, ID: user, Enabled: true})
	r = r.WithContext(ctx)
	if etag != "" {
		r.Header.Set("If-Match", `"`+etag+`"`)
	}
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	return w
}

type savedQueryTestSession func(context.Context, c.SessionCheck) (c.Session, error)

func (f savedQueryTestSession) CheckSession(ctx context.Context, check c.SessionCheck) (c.Session, error) {
	return f(ctx, check)
}

func TestSavedQueryMySQLFieldReplacement(t *testing.T) {
	f := newSavedQueriesFixture(t)
	from := f.definition.Schema.Properties[1]
	to := from
	to.ID, to.Name = c.NewID(), "新版说明"
	next := cloneMigrationDefinition(f.definition)
	next.Schema.Properties = append(next.Schema.Properties, to)
	operation := c.NewID()
	if res := f.prepare(next, digest(f.definition), operation); res.Code != 200 {
		t.Fatalf("prepare replacement field: %d %s", res.Code, res.Body)
	}
	f.activate(next, operation)
	f.input.Source = c.SavedQuerySource{Kind: "ontology-sql", Text: "SELECT 原说明"}
	f.input.Query.Select = []string{from.ID}
	f.input.Query.OrderBy = []c.Order{{Field: from.ID, Direction: "asc"}}
	f.input.Query.Where.Field = from.ID
	f.input.Parameters = []c.SavedQueryParameter{declarationForProperty("state", from, false)}
	saved := mutationDecode[c.SavedQuery](t, f.own("POST", "/data/saved-queries", "", f.input, 201))
	path := "/data/saved-queries/" + saved.ID
	body := c.SavedQueryFieldReplacement{FromFieldID: from.ID, ToFieldID: to.ID}
	if res := f.call("POST", path+"/replace-field-preview", f.tenant, "other-user", saved.ETag, body); res.Code != 404 {
		t.Fatalf("other account previewed a private template: %d", res.Code)
	}
	f.own("POST", path+"/replace-field-preview", "stale", body, 412)
	f.authorize = func(req c.AuthorizationRequest) c.Decision {
		decision := f.decision
		if req.Operation == "instance.query" {
			decision.ReadFields = []string{from.ID}
		}
		return decision
	}
	f.own("POST", path+"/replace-field-preview", saved.ETag, body, 403)
	f.authorize = nil
	preview := mutationDecode[c.SavedQueryInput](t, f.own("POST", path+"/replace-field-preview", saved.ETag, body, 200))
	if preview.Query.Select[0] != to.ID || preview.Query.OrderBy[0].Field != to.ID ||
		preview.Query.Where.Field != to.ID || preview.Query.Where.Parameter != "state" || preview.Source.Text != "" {
		t.Fatalf("unexpected replacement: %+v", preview)
	}
	old := mutationDecode[c.SavedQuery](t, f.own("GET", path, "", nil, 200))
	if old.ETag != saved.ETag || old.Query.Select[0] != from.ID {
		t.Fatal("preview modified the saved template")
	}
	updated := mutationDecode[c.SavedQuery](t, f.own("PUT", path, saved.ETag, preview, 200))
	if updated.Query.Select[0] != to.ID || updated.ETag == saved.ETag {
		t.Fatal("explicit save did not replace the stable field reference")
	}
	f.own("PUT", path, saved.ETag, preview, 412)

	f.input.Name = "批量切换甲"
	first := mutationDecode[c.SavedQuery](t, f.own("POST", "/data/saved-queries", "", f.input, 201))
	f.input.Name = "批量切换乙"
	second := mutationDecode[c.SavedQuery](t, f.own("POST", "/data/saved-queries", "", f.input, 201))
	batch := c.SavedQueryReplacementBatch{SchemaID: next.ID, FromFieldID: from.ID, ToFieldID: to.ID,
		Items: []c.SavedQueryReplacementItem{{ID: first.ID, ETag: first.ETag}, {ID: second.ID, ETag: second.ETag}}}
	const batchPath = "/data/saved-queries/replace-fields"
	f.own("POST", batchPath+"/preview", "", batch, 200)
	batch.Items[1].ETag = "stale"
	f.own("POST", batchPath, "", batch, 412)
	firstPath := "/data/saved-queries/" + first.ID
	unchanged := mutationDecode[c.SavedQuery](t, f.own("GET", firstPath, "", nil, 200))
	if unchanged.ETag != first.ETag || unchanged.Query.Select[0] != from.ID {
		t.Fatal("a stale item changed another template")
	}
	batch.Items[1].ETag = second.ETag
	trigger := quote(physical("tr_batch_", second.ID))
	lastID := max(first.ID, second.ID)
	if _, err := f.engine.DB().Exec("CREATE TRIGGER " + trigger + " BEFORE UPDATE ON af_data_saved_queries FOR EACH ROW " +
		"BEGIN IF OLD.id='" + lastID + "' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='test batch failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TRIGGER IF EXISTS " + trigger) })
	f.own("POST", batchPath, "", batch, 500)
	for _, original := range []c.SavedQuery{first, second} {
		current := mutationDecode[c.SavedQuery](t, f.own("GET", "/data/saved-queries/"+original.ID, "", nil, 200))
		if current.ETag != original.ETag {
			t.Fatal("failure on the last update did not roll back the batch")
		}
	}
	if _, err := f.engine.DB().Exec("DROP TRIGGER " + trigger); err != nil {
		t.Fatal(err)
	}
	f.own("POST", batchPath, "", batch, 200)
	for _, original := range []c.SavedQuery{first, second} {
		current := mutationDecode[c.SavedQuery](t, f.own("GET", "/data/saved-queries/"+original.ID, "", nil, 200))
		if current.ETag == original.ETag || current.Query.Select[0] != to.ID || current.Query.Where.Field != to.ID {
			t.Fatalf("template was not replaced: %+v", current)
		}
	}
}

func TestSavedQueryMySQLSharing(t *testing.T) {
	f := newSavedQueriesFixture(t)
	group := c.SessionGroup{ID: c.NewID(), Name: "复核组"}
	session := c.User{TenantID: f.tenant, ID: "saved-owner", Enabled: true, SessionGroups: []c.SessionGroup{group}}
	f.config.SessionChecker = savedQueryTestSession(func(context.Context, c.SessionCheck) (c.Session, error) {
		return c.Session{User: session, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	f.app = NewHandler(f.config)
	for range 2 {
		response := f.request("POST", "/data/schemas/"+f.definition.ID+"/instances", c.WriteRequest{
			IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{f.definition.Schema.Properties[0].ID: raw("A")},
		}, false)
		if response.Code != 201 {
			t.Fatalf("seed shared query: %d %s", response.Code, response.Body)
		}
	}
	saved := mutationDecode[c.SavedQuery](t, f.own("POST", "/data/saved-queries", "", f.input, 201))
	path := "/data/saved-queries/" + saved.ID
	f.own("PUT", path+"/sharing", saved.ETag, c.SavedQuerySharing{GroupID: group.ID}, 204)
	owner := mutationDecode[c.SavedQuery](t, f.own("GET", path, "", nil, 200))
	if owner.GroupID != group.ID || owner.ETag == saved.ETag {
		t.Fatalf("share did not change the public concurrency token: %+v", owner)
	}
	session.ID = "member"
	call := func(method, path string, body any, status int) *httptest.ResponseRecorder {
		t.Helper()
		res := f.call(method, path, f.tenant, session.ID, owner.ETag, body)
		if res.Code != status {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, res.Code, status, res.Body)
		}
		return res
	}
	page := mutationDecode[c.SavedQueryPage](t, call("GET", "/data/saved-queries?scope=shared", nil, 200))
	if len(page.Data) != 1 || !page.Data[0].Shared || page.Data[0].ID != saved.ID {
		t.Fatalf("unexpected shared list: %+v", page)
	}
	call("GET", path, nil, 200)
	session.TenantID = f.tenant + "-other"
	if response := f.call("GET", path, session.TenantID, session.ID, "", nil); response.Code != 404 {
		t.Fatalf("shared template crossed tenant boundary: %d", response.Code)
	}
	session.TenantID = f.tenant
	intent := c.SavedQueryExecuteRequest{Parameters: map[string]json.RawMessage{"state": raw("A")}}
	result := mutationDecode[c.QueryResult](t, call("POST", path+"/execute", intent, 200))
	if len(result.Data) != 1 || result.NextCursor == "" {
		t.Fatalf("shared query did not return a continuation: %+v", result)
	}
	intent.Cursor = result.NextCursor
	call("POST", path+"/execute", intent, 200)
	call("PUT", path+"/sharing", c.SavedQuerySharing{}, 404)
	call("DELETE", path, nil, 404)
	session.SessionGroups = nil
	call("GET", path, nil, 404)
	call("POST", path+"/execute", intent, 404)
	session.ID = "saved-owner"
	f.own("PUT", path+"/sharing", owner.ETag, c.SavedQuerySharing{}, 204)
	session.ID = "member"
	session.SessionGroups = []c.SessionGroup{group}
	call("GET", path, nil, 404)
	owner = mutationDecode[c.SavedQuery](t, f.own("GET", path, "", nil, 200))
	session.ID = "saved-owner"
	f.own("PUT", path+"/sharing", owner.ETag, c.SavedQuerySharing{GroupID: group.ID}, 204)
	session.ID = "member"
	call("POST", path+"/execute", intent, 422)
}

func (f *savedQueriesFixture) own(method, path, etag string, body any, want int) *httptest.ResponseRecorder {
	f.t.Helper()
	w := f.call(method, path, f.tenant, "saved-owner", etag, body)
	if w.Code != want {
		f.t.Fatalf("%s %s: HTTP%d want%d: %s", method, path, w.Code, want, w.Body)
	}
	return w
}

func TestSavedQueryMySQLDefinitionFilter(t *testing.T) {
	f := newSavedQueriesFixture(t)
	saved := mutationDecode[c.SavedQuery](t, f.own("POST", "/data/saved-queries", "", f.input, 201))
	f.input.Name = "第二份查询"
	f.own("POST", "/data/saved-queries", "", f.input, 201)
	path := "/data/saved-queries?limit=1&definitionId="
	first := mutationDecode[c.SavedQueryPage](t, f.own("GET", path+f.definition.ID, "", nil, 200))
	if len(first.Data) != 1 || !first.HasMore || first.NextCursor == "" {
		t.Fatalf("unexpected first page: %+v", first)
	}
	second := mutationDecode[c.SavedQueryPage](t, f.own("GET", path+f.definition.ID+"&cursor="+first.NextCursor, "", nil, 200))
	if len(second.Data) != 1 || second.HasMore || second.Data[0].ID == first.Data[0].ID {
		t.Fatalf("unexpected second page: %+v", second)
	}
	for _, id := range []string{saved.Parameters[0].EnumID, c.NewID()} {
		page := mutationDecode[c.SavedQueryPage](t, f.own("GET", path+id, "", nil, 200))
		if (len(page.Data) == 1) != (id == saved.Parameters[0].EnumID) {
			t.Fatalf("wrong matches for %s: %+v", id, page)
		}
		f.own("GET", path+id+"&cursor="+first.NextCursor, "", nil, 422)
	}
	f.own("GET", path, "", nil, 422)
	for _, identity := range [][2]string{{f.tenant, "other-user"}, {f.tenant + "-other", "saved-owner"}} {
		response := f.call("GET", path+f.definition.ID, identity[0], identity[1], "", nil)
		if response.Code != 200 || len(mutationDecode[c.SavedQueryPage](t, response).Data) != 0 {
			t.Fatalf("filtered list escaped owner scope: %d %s", response.Code, response.Body)
		}
	}
}

func TestSavedQueryMySQLFieldFilter(t *testing.T) {
	f := newSavedQueriesFixture(t)
	f.own("POST", "/data/saved-queries", "", f.input, 201)
	f.input.Name = "第二份字段查询"
	f.own("POST", "/data/saved-queries", "", f.input, 201)
	path := "/data/saved-queries?limit=1&definitionId=" + f.definition.ID
	filter := path + "&fieldId=" + f.input.Query.Select[0]
	first := mutationDecode[c.SavedQueryPage](t, f.own("GET", filter, "", nil, 200))
	if len(first.Data) != 1 || !first.HasMore || first.NextCursor == "" {
		t.Fatalf("unexpected first page: %+v", first)
	}
	second := mutationDecode[c.SavedQueryPage](t, f.own("GET", filter+"&cursor="+first.NextCursor, "", nil, 200))
	if len(second.Data) != 1 || second.HasMore || second.Data[0].ID == first.Data[0].ID {
		t.Fatalf("unexpected second page: %+v", second)
	}
	other := path + "&fieldId=unreferenced"
	if page := mutationDecode[c.SavedQueryPage](t, f.own("GET", other, "", nil, 200)); len(page.Data) != 0 || page.HasMore {
		t.Fatalf("unexpected matches: %+v", page)
	}
	f.own("GET", other+"&cursor="+first.NextCursor, "", nil, 422)
	f.own("GET", filter+"&scope=shared", "", nil, 422)
	f.own("GET", "/data/saved-queries?fieldId=unscoped", "", nil, 422)
	for _, identity := range [][2]string{{f.tenant, "other-user"}, {f.tenant + "-other", "saved-owner"}} {
		response := f.call("GET", filter, identity[0], identity[1], "", nil)
		if response.Code != 200 || len(mutationDecode[c.SavedQueryPage](t, response).Data) != 0 {
			t.Fatalf("filtered list escaped owner scope: %d %s", response.Code, response.Body)
		}
	}
}

func TestSavedQueryFieldFilterMatchesStructuralRoleReferences(t *testing.T) {
	query := c.QuerySpec{
		From: c.Source{SchemaID: "orders"},
		Rows: &c.RowQuery{Nodes: []c.RowQueryNode{
			{ID: "order", SchemaID: "orders"}, {ID: "parent", SchemaID: "orders"},
			{ID: "customer", SchemaID: "customers"},
		}},
		Where: &c.Expression{Op: "and", Args: []c.Expression{
			{Op: "eq", Field: "parent.state", Value: json.RawMessage(`"order.amount"`)},
			{Op: "eq", Field: "customer.amount"},
		}},
	}
	if !savedQueryUsesField(&query, "orders", "state") ||
		!savedQueryUsesField(&query, "customers", "amount") ||
		savedQueryUsesField(&query, "orders", "amount") ||
		savedQueryUsesField(&query, "orders", "stat") {
		t.Fatal("field filter did not use exact structural role references")
	}
}

func TestSavedQueryMySQLTenantImpact(t *testing.T) {
	f := newSavedQueriesFixture(t)
	saved := mutationDecode[c.SavedQuery](t, f.own("POST", "/data/saved-queries", "", f.input, 201))
	path := "/internal/definitions/" + f.definition.ID + "/saved-query-impact"
	if w := f.request("GET", path, nil, false); w.Code != 401 {
		t.Fatalf("user session accessed internal impact: %d", w.Code)
	}
	check := func(path, tenant string, wantStatus int, referenced bool) {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer "+f.service)
		r.Header.Set("X-Tenant-ID", tenant)
		w := httptest.NewRecorder()
		f.app.ServeHTTP(w, r)
		if w.Code != wantStatus || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("impact: status %d body %s", w.Code, w.Body)
		}
		if wantStatus == 200 && w.Body.String() != fmt.Sprintf("{\"referenced\":%t}\n", referenced) {
			t.Fatalf("unexpected impact response: %s", w.Body)
		}
	}
	check(path, f.tenant, 200, true)
	check(path, f.tenant+"-other", 200, false)
	if len(saved.Parameters) != 1 || saved.Parameters[0].EnumID == "" {
		t.Fatal("fixture did not persist an enum parameter binding")
	}
	enumPath := "/internal/definitions/" + saved.Parameters[0].EnumID + "/saved-query-impact"
	t.Run("OtherTenantDuringWrite", func(t *testing.T) {
		tx, err := f.engine.DB().BeginTx(f.ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var id string
		if err := tx.QueryRowContext(f.ctx, "SELECT id FROM af_data_saved_queries WHERE tenant_id=? AND user_id=? AND id=? FOR UPDATE", f.tenant, "saved-owner", saved.ID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", enumPath, nil)
		r.Header.Set("Authorization", "Bearer "+f.service)
		r.Header.Set("X-Tenant-ID", f.tenant+"-other")
		r.Header.Set("X-Ontology-Enum-Admission", "final")
		w := httptest.NewRecorder()
		f.app.ServeHTTP(w, r)
		var impact c.SavedQueryDefinitionImpact
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &impact) != nil || !impact.EnumAdmissionChecked || impact.Referenced {
			t.Fatalf("foreign tenant's pending write contaminated final check: %d", w.Code)
		}
	})
	check(enumPath, f.tenant, 200, true)
	check(enumPath, f.tenant+"-other", 200, false)
	check(path, "", 400, false)
	check(path+"?extra=true", f.tenant, 422, false)
	missing := "/internal/definitions/" + c.NewID() + "/saved-query-impact"
	check(missing, f.tenant, 200, false)
	for i := 0; i < savedQueryImpactBudget; i++ {
		if i == savedQueryImpactBudget-1 {
			check(missing, f.tenant, 200, false)
		}
		if _, err := f.engine.DB().Exec(`INSERT INTO af_data_saved_queries
 (tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at)
 SELECT tenant_id,?,id,name,name_key,template_json,etag,created_at,updated_at
 FROM af_data_saved_queries WHERE tenant_id=? AND user_id=? AND id=?`,
			fmt.Sprintf("fixture-owner-%d", i), f.tenant, "saved-owner", saved.ID); err != nil {
			t.Fatal(err)
		}
	}
	check(missing, f.tenant, 422, false)
	check(enumPath, f.tenant, 200, true)
	check(path, f.tenant, 200, true)
}

func TestSavedQueryMySQLCRUDIsolationETagAndCurrentAuthorization(t *testing.T) {
	f := newSavedQueriesFixture(t)
	saved := mutationDecode[c.SavedQuery](t, f.own("POST", "/data/saved-queries", "", f.input, 201))
	path := "/data/saved-queries/" + saved.ID
	if saved.ETag == "" || saved.Query.Where.Parameter != "state" || len(saved.Query.Where.Value) != 0 {
		t.Fatal("saved template lost placeholder or ETag")
	}
	f.own("GET", path, "", nil, 200)
	for _, identity := range [][2]string{{f.tenant, "other-user"}, {f.tenant + "-other", "saved-owner"}} {
		for _, method := range []string{"GET", "DELETE", "PUT"} {
			w := f.call(method, path, identity[0], identity[1], saved.ETag, f.input)
			if w.Code != 404 && !(method == "PUT" && w.Code == 422) {
				t.Fatalf("private template exposed across identity: %s %d %s", method, w.Code, w.Body)
			}
		}
		if w := f.call("POST", path+"/execute", identity[0], identity[1], "", c.SavedQueryExecuteRequest{Parameters: map[string]json.RawMessage{"state": raw("A")}}); w.Code != 404 {
			t.Fatal("execution accepted another owner's query")
		}
	}
	f.own("PUT", path, "", f.input, 428)
	f.own("DELETE", path, "stale", nil, 412)
	f.input.Name = "已改名的查询"
	updated := mutationDecode[c.SavedQuery](t, f.own("PUT", path, saved.ETag, f.input, 200))
	f.own("PUT", path, saved.ETag, f.input, 412)
	if updated.ETag == saved.ETag || updated.CreatedAt != saved.CreatedAt {
		t.Fatal("update ETag or original creation time invalid")
	}
	// Exact runtime values are never stored with the template or a result.
	created := f.request("POST", "/data/schemas/"+f.definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{f.definition.Schema.Properties[0].ID: raw("A")}}, false)
	if created.Code != 201 {
		t.Fatalf("create saved-query record: %d %s", created.Code, created.Body)
	}
	result := mutationDecode[c.QueryResult](t, f.own("POST", path+"/execute", "", c.SavedQueryExecuteRequest{Parameters: map[string]json.RawMessage{"state": raw("A")}}, 200))
	if len(result.Data) != 1 {
		t.Fatal("bound saved query did not execute")
	}
	f.own("POST", path+"/execute", "", c.SavedQueryExecuteRequest{Parameters: map[string]json.RawMessage{"state": raw("可用")}}, 422)
	f.own("POST", path+"/execute", "", map[string]any{"parameters": map[string]string{"state": "A"}, "result": "do-not-persist"}, 400)
	var persisted string
	if err := f.engine.DB().QueryRow("SELECT template_json FROM af_data_saved_queries WHERE tenant_id=? AND user_id=? AND id=?", f.tenant, "saved-owner", saved.ID).Scan(&persisted); err != nil || strings.Contains(persisted, `"value"`) || strings.Contains(persisted, `"A"`) || strings.Contains(persisted, "do-not-persist") {
		t.Fatalf("runtime value entered saved template: %v", err)
	}
	f.decision.Allow = false
	denied := f.own("GET", path, "", nil, 403)
	if strings.Contains(denied.Body.String(), "source") || strings.Contains(denied.Body.String(), f.definition.Schema.Properties[0].ID) {
		t.Fatal("revoked detail exposed old metadata")
	}
	f.own("POST", path+"/execute", "", c.SavedQueryExecuteRequest{Parameters: map[string]json.RawMessage{"state": raw("A")}}, 403)
	page := mutationDecode[c.SavedQueryPage](t, f.own("GET", "/data/saved-queries", "", nil, 200))
	if len(page.Data) != 1 || page.Data[0].Name != f.input.Name {
		t.Fatal("revoked template could not be identified for deletion")
	}
	f.own("DELETE", path, updated.ETag, nil, 204)
	f.own("GET", path, "", nil, 404)
}

func TestSavedQueryMySQLConcurrentQuotaAndSignedPagination(t *testing.T) {
	f := newSavedQueriesFixture(t)
	encoded, _ := json.Marshal(f.input)
	now := time.Now().UTC()
	for i := 0; i < c.MaxSavedQueries-1; i++ {
		name := fmt.Sprintf("已有查询%03d", i)
		if _, err := f.engine.DB().Exec("INSERT INTO af_data_saved_queries (tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?)", f.tenant, "saved-owner", c.NewID(), name, nameKey(name), string(encoded), digest(name), now, now); err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	responses := make(chan int, 2)
	var workers sync.WaitGroup
	for i := 0; i < 2; i++ {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			<-start
			input := f.input
			input.Name = fmt.Sprintf("并发查询%d", index)
			responses <- f.call("POST", "/data/saved-queries", f.tenant, "saved-owner", "", input).Code
		}(i)
	}
	close(start)
	workers.Wait()
	close(responses)
	statuses := map[int]int{}
	for code := range responses {
		statuses[code]++
	}
	if statuses[201] != 1 || statuses[422] != 1 {
		t.Fatalf("concurrent creates exceeded quota or did not serialize: %v", statuses)
	}
	var count int
	if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_saved_queries WHERE tenant_id=? AND user_id=?", f.tenant, "saved-owner").Scan(&count); err != nil || count != c.MaxSavedQueries {
		t.Fatalf("quota not enforced: count=%d err=%v", count, err)
	}
	first := mutationDecode[c.SavedQueryPage](t, f.own("GET", "/data/saved-queries?limit=1", "", nil, 200))
	if len(first.Data) != 1 || !first.HasMore || first.NextCursor == "" {
		t.Fatal("bounded list did not provide continuation")
	}
	f.own("GET", "/data/saved-queries?limit=1&cursor="+first.NextCursor, "", nil, 200)
	if w := f.call("GET", "/data/saved-queries?limit=1&cursor="+first.NextCursor, f.tenant, "another-user", "", nil); w.Code != 422 {
		t.Fatal("signed cursor accepted for another user")
	}
	f.own("GET", "/data/saved-queries?limit=51", "", nil, 422)
	f.own("GET", "/data/saved-queries?limit=1&limit=2", "", nil, 400)
}

func TestSavedQueryMySQLConcurrentUpdatesUseStrongETag(t *testing.T) {
	f := newSavedQueriesFixture(t)
	saved := mutationDecode[c.SavedQuery](t, f.own("POST", "/data/saved-queries", "", f.input, 201))
	start := make(chan struct{})
	responses := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func(index int) {
			<-start
			input := f.input
			input.Name = fmt.Sprintf("修改%d", index)
			responses <- f.call("PUT", "/data/saved-queries/"+saved.ID, f.tenant, "saved-owner", saved.ETag, input).Code
		}(i)
	}
	close(start)
	statuses := map[int]int{}
	for i := 0; i < 2; i++ {
		statuses[<-responses]++
	}
	if statuses[200] != 1 || statuses[412] != 1 {
		t.Fatalf("ETag allowed lost update: %v", statuses)
	}
}
