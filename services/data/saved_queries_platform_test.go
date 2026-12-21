package data

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLSavedQueryStore(t *testing.T) {
	testSavedQueryStore(t, "mysql")
}

func TestPostgreSQLSavedQueryStore(t *testing.T) {
	testSavedQueryStore(t, "postgresql")
}

const savedStorePath = "/data/saved-queries"

type savedStoreBrowser struct {
	t           *testing.T
	app         http.Handler
	token, csrf string
}

func (b savedStoreBrowser) request(method, suffix, match string, input any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if input != nil {
		_ = json.NewEncoder(&buf).Encode(input)
	}
	const origin = "http://example.test"
	r := httptest.NewRequestWithContext(b.t.Context(), method, origin+savedStorePath+suffix, &buf)
	r.Header.Set("Origin", origin)
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: b.token})
	r.Header.Set("X-CSRF-Token", b.csrf)
	if match != "" {
		r.Header.Set("If-Match", match)
	}
	w := httptest.NewRecorder()
	b.app.ServeHTTP(w, r)
	return w
}

func (b savedStoreBrowser) check(method, suffix, match string, input any, want int, out any) {
	b.t.Helper()
	w := b.request(method, suffix, match, input)
	if w.Code != want {
		b.t.Fatalf("saved query %s returned HTTP %d, want %d", method, w.Code, want)
	}
	if out != nil && json.Unmarshal(w.Body.Bytes(), out) != nil {
		b.t.Fatal("decode saved query response")
	}
	if saved, ok := out.(*c.SavedQuery); ok {
		if saved.ID == "" || saved.ETag == "" || w.Header().Get("ETag") != `"`+saved.ETag+`"` {
			b.t.Fatal("missing saved query identity or mismatched strong ETag")
		}
	}
}

func (b savedStoreBrowser) create(input c.SavedQueryInput) c.SavedQuery {
	b.t.Helper()
	var saved c.SavedQuery
	b.check("POST", "", "", input, 201, &saved)
	return saved
}

func (b savedStoreBrowser) get(id string) c.SavedQuery {
	b.t.Helper()
	var saved c.SavedQuery
	b.check("GET", "/"+id, "", nil, 200, &saved)
	if saved.ID != id {
		b.t.Fatal("unexpected saved query identity")
	}
	return saved
}

func (b savedStoreBrowser) list(suffix string) c.SavedQueryPage {
	b.t.Helper()
	var page c.SavedQueryPage
	b.check("GET", suffix, "", nil, 200, &page)
	return page
}

func testSavedQueryStore(t *testing.T, driver string) {
	engine := savedPlatformTestEngine(t, driver)
	db := engine.DB()
	tenant, other := c.NewID(), c.NewID()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_saved_queries", "af_data_saved_query_owners", "af_data_gates"} {
			statement := sourceBind(driver, "DELETE FROM "+table+" WHERE tenant_id IN (?,?)")
			if _, err := db.ExecContext(ctx, statement, tenant, other); err != nil {
				t.Errorf("clean saved query fixture in %s", table)
			}
		}
	})

	// Only ready gates are needed to admit templates. No business tables exist.
	model, alternate := c.NewID(), c.NewID()
	from, to := c.NewID(), c.NewID()
	current := make(map[string]c.CurrentDefinition)
	for _, id := range []string{model, alternate} {
		d := c.Definition{ID: id, TenantID: tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: "模型",
			Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
				{ID: from, Name: "原名称", DataType: "string"}, {ID: to, Name: "新名称", DataType: "string"},
			}}}
		current[id] = c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"}
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal("encode saved query model")
		}
		const gate = `INSERT INTO af_data_gates
			(tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature)
			VALUES (?,?,?,'',?,'ready',?,?)`
		if _, err := db.ExecContext(t.Context(), sourceBind(driver, gate), tenant, id, current[id].ETag, c.NewID(), string(raw), storageSignature(d)); err != nil {
			t.Fatal("insert saved query gate")
		}
	}
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, matched := strings.CutPrefix(r.URL.Path, "/metadata/definitions/")
		def, ok := current[id]
		if !matched || r.Method != "GET" || !ok || r.Header.Get("X-Tenant-ID") != tenant {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, def)
	}))
	t.Cleanup(metadata.Close)

	group := c.SessionGroup{ID: c.NewID(), Name: "复核组"}
	sessions := map[string]c.Session{}
	checker := savedQueryTestSession(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		return sessions[check.Token], nil
	})
	denied := c.NewID()
	auth := authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		allow := req.Operation == "definition.read" || req.Operation == "instance.query" && p.Subject != denied
		return c.Decision{Allow: allow, State: "current", ReadFields: []string{from, to}}, nil
	})
	cfg := Config{Engine: engine, MetadataURL: metadata.URL, ServiceToken: c.NewID(), CursorSecret: c.NewID(), Authorizer: auth, SessionChecker: checker}
	app := platform.ProtectSessionRoutes(cfg.ServiceToken, false, checker, NewHandler(cfg))
	browser := func(t *testing.T, scope, user string, groups ...c.SessionGroup) savedStoreBrowser {
		b := savedStoreBrowser{t: t, app: app, token: digest(c.NewID()), csrf: digest(c.NewID())}
		sessions[b.token] = c.Session{User: c.User{ID: user, TenantID: scope, Enabled: true, SessionGroups: groups}, CSRFToken: b.csrf, ExpiresAt: time.Now().Add(time.Hour).Unix()}
		return b
	}
	template := func(name, schema, field string) c.SavedQueryInput {
		return c.SavedQueryInput{Name: name, Source: c.SavedQuerySource{Kind: "visual"},
			Query: c.QuerySpec{From: c.Source{SchemaID: schema}, Select: []string{field}, Page: c.Page{Limit: 10},
				Where: &c.Expression{Op: "eq", Field: field, Parameter: "value"}, OrderBy: []c.Order{{Field: field, Direction: "asc"}}},
			Parameters: []c.SavedQueryParameter{{Name: "value", DataType: "string"}}}
	}
	strong := func(tag string) string { return `"` + tag + `"` }

	t.Run("private templates and preconditions", func(t *testing.T) {
		user := c.NewID()
		owner := browser(t, tenant, user)
		input := template(" Café ", model, from)
		first := owner.create(input)
		path := "/" + first.ID
		saved := owner.get(first.ID)
		if saved.Name != "Café" || saved.ETag != first.ETag || saved.CreatedAt == "" || saved.Shared || saved.GroupID != "" ||
			saved.Query.Where == nil || saved.Query.Where.Parameter != "value" || len(saved.Query.Where.Value) != 0 || !slices.Equal(saved.Parameters, input.Parameters) {
			t.Fatal("private template lost normalization, parameters or identity")
		}
		input.Name = "CAFE\u0301"
		var conflict c.Error
		owner.check("POST", "", "", input, 409, &conflict)
		if conflict.Code != "constraint_conflict" {
			t.Fatal("duplicate normalized name did not report a unique constraint conflict")
		}
		peer := browser(t, tenant, c.NewID())
		peer.create(input)
		for _, outsider := range []savedStoreBrowser{peer, browser(t, other, user)} {
			outsider.check("GET", path, "", nil, 404, nil)
			outsider.check("DELETE", path, strong(saved.ETag), nil, 404, nil)
		}
		input.Name = "修订查询"
		for _, match := range []string{"", "*", "W/" + strong(saved.ETag), strong(saved.ETag) + ", " + strong(saved.ETag)} {
			owner.check("PUT", path, match, input, 428, nil)
		}
		var updated c.SavedQuery
		owner.check("PUT", path, strong(saved.ETag), input, 200, &updated)
		if updated.ID != saved.ID || updated.ETag == saved.ETag || updated.CreatedAt != saved.CreatedAt || owner.get(saved.ID).Name != input.Name {
			t.Fatal("saved query update did not preserve identity and rotate ETag")
		}
		// The rename frees the original key. A conflicting rename must not
		// change the second template or consume its precondition.
		second := owner.create(template(saved.Name, model, to))
		owner.check("PUT", "/"+second.ID, strong(second.ETag), input, 409, nil)
		if reread := owner.get(second.ID); reread.ETag != second.ETag || reread.Name != saved.Name {
			t.Fatal("duplicate rename changed the saved template")
		}
		owner.check("DELETE", "/"+second.ID, strong(second.ETag), nil, 204, nil)
		owner.check("PUT", path, strong(saved.ETag), input, 412, nil)
		owner.check("DELETE", path, "", nil, 428, nil)
		owner.check("DELETE", path, strong(saved.ETag), nil, 412, nil)
		owner.check("DELETE", path, strong(updated.ETag), nil, 204, nil)
		owner.check("GET", path, "", nil, 404, nil)
		if len(owner.list("").Data) != 0 {
			t.Fatal("deleted template remained in the directory")
		}
	})

	t.Run("filtered pages and batch replacement", func(t *testing.T) {
		owner := browser(t, tenant, c.NewID())
		a := owner.create(template("切换一", model, from))
		b := owner.create(template("切换二", model, from))
		owner.create(template("其他字段", model, to))
		owner.create(template("其他模型", alternate, from))
		filter := "?definitionId=" + model
		if len(owner.list(filter).Data) != 3 {
			t.Fatal("definition filter ignored model identity")
		}
		fieldFilter := filter + "&fieldId=" + from
		first := owner.list(fieldFilter + "&limit=1")
		if len(first.Data) != 1 || !first.HasMore || first.NextCursor == "" {
			t.Fatal("missing filtered continuation")
		}
		cursor := "&cursor=" + url.QueryEscape(first.NextCursor)
		second := owner.list(fieldFilter + "&limit=1" + cursor)
		if len(second.Data) != 1 || second.HasMore || second.NextCursor != "" || first.Data[0].ID >= second.Data[0].ID {
			t.Fatal("invalid final filtered page")
		}
		ids := []string{a.ID, b.ID}
		slices.Sort(ids)
		if first.Data[0].ID != ids[0] || second.Data[0].ID != ids[1] {
			t.Fatal("filtered pages returned other templates")
		}
		owner.check("GET", filter+"&limit=1"+cursor, "", nil, 422, nil)
		browser(t, tenant, c.NewID()).check("GET", fieldFilter+"&limit=1"+cursor, "", nil, 422, nil)
		owner.check("GET", "?fieldId="+from, "", nil, 422, nil)

		batch := c.SavedQueryReplacementBatch{SchemaID: model, FromFieldID: from, ToFieldID: to,
			Items: []c.SavedQueryReplacementItem{{ID: a.ID, ETag: a.ETag}, {ID: b.ID, ETag: b.ETag}}}
		var preview c.SavedQueryPage
		owner.check("POST", "/replace-fields/preview", "", batch, 200, &preview)
		if len(preview.Data) != 2 || owner.get(a.ID).ETag != a.ETag || owner.get(b.ID).ETag != b.ETag {
			t.Fatal("batch preview changed saved templates")
		}
		batch.Items[1].ETag = digest(c.NewID())
		owner.check("POST", "/replace-fields", "", batch, 412, nil)
		if owner.get(a.ID).ETag != a.ETag || owner.get(b.ID).ETag != b.ETag {
			t.Fatal("stale batch persisted a change")
		}
		batch.Items[1].ETag = b.ETag
		var applied c.SavedQueryPage
		owner.check("POST", "/replace-fields", "", batch, 200, &applied)
		if len(applied.Data) != 2 || len(owner.list(fieldFilter).Data) != 0 || len(owner.list(filter+"&fieldId="+to).Data) != 3 {
			t.Fatal("batch replacement did not update field references")
		}
		for _, old := range batch.Items {
			saved := owner.get(old.ID)
			q := saved.Query
			if saved.ETag == old.ETag || !slices.Equal(q.Select, []string{to}) || q.Where == nil || q.Where.Field != to ||
				q.Where.Parameter != "value" || len(q.OrderBy) != 1 || q.OrderBy[0].Field != to {
				t.Fatal("batch replacement lost a field binding or parameter")
			}
		}
	})

	t.Run("group sharing and current permissions", func(t *testing.T) {
		owner := browser(t, tenant, c.NewID(), group)
		memberID := c.NewID()
		member := browser(t, tenant, memberID, group)
		input := template("共享查询", model, from)
		input.Source = c.SavedQuerySource{Kind: "ontology-sql", Text: "仅所有者可见的编辑文本"}
		saved := owner.create(input)
		path := "/" + saved.ID
		member.check("GET", path, "", nil, 404, nil)
		owner.check("PUT", path+"/sharing", strong(saved.ETag), c.SavedQuerySharing{GroupID: c.NewID()}, 422, nil)
		owner.check("PUT", path+"/sharing", strong(saved.ETag), c.SavedQuerySharing{GroupID: group.ID}, 204, nil)
		shared := owner.get(saved.ID)
		if shared.GroupID != group.ID || shared.Shared || shared.Source.Text != input.Source.Text || shared.ETag == saved.ETag {
			t.Fatal("owner sharing state or concurrency token mismatch")
		}
		owner.check("PUT", path+"/sharing", strong(saved.ETag), c.SavedQuerySharing{}, 412, nil)
		scope := "?scope=shared&definitionId=" + model
		page := member.list(scope)
		if len(page.Data) != 1 || !page.Data[0].Shared || page.Data[0].ID != saved.ID ||
			len(member.list("").Data) != 0 || len(owner.list(scope).Data) != 0 {
			t.Fatal("private and shared directories overlap")
		}
		view := member.get(saved.ID)
		if !view.Shared || view.GroupID != group.ID || view.Source.Text != "" || view.ETag != shared.ETag {
			t.Fatal("shared detail did not preserve group scope or hide editor text")
		}
		member.check("PUT", path, strong(view.ETag), input, 404, nil)
		member.check("PUT", path+"/sharing", strong(view.ETag), c.SavedQuerySharing{}, 404, nil)
		member.check("DELETE", path, strong(view.ETag), nil, 404, nil)
		var forbidden c.Error
		browser(t, tenant, denied, group).check("GET", path, "", nil, 403, &forbidden)
		if forbidden.Code != "forbidden" {
			t.Fatal("shared detail did not recheck the reader's query permission")
		}
		for _, outsider := range []savedStoreBrowser{browser(t, tenant, memberID), browser(t, other, memberID, group)} {
			outsider.check("GET", path, "", nil, 404, nil)
			if len(outsider.list(scope).Data) != 0 {
				t.Fatal("shared directory escaped current group or tenant")
			}
		}
		owner.check("PUT", path+"/sharing", strong(shared.ETag), c.SavedQuerySharing{}, 204, nil)
		member.check("GET", path, "", nil, 404, nil)
		if len(member.list(scope).Data) != 0 || owner.get(saved.ID).GroupID != "" {
			t.Fatal("cancelled share remained visible")
		}
	})

	t.Run("concurrent per-owner quota", func(t *testing.T) {
		user := c.NewID()
		owner := browser(t, tenant, user)
		for i := 0; i < c.MaxSavedQueries-1; i++ {
			owner.create(template(fmt.Sprintf("已有%03d", i), model, from))
		}
		// Use different definition gates so only the owner lock serializes admission.
		inputs := []c.SavedQueryInput{template("并发一", model, from), template("并发二", alternate, from)}
		var ready, done sync.WaitGroup
		start := make(chan struct{})
		var results [2]*httptest.ResponseRecorder
		for i := range inputs {
			ready.Add(1)
			done.Go(func() {
				ready.Done()
				<-start
				results[i] = owner.request("POST", "", "", inputs[i])
			})
		}
		ready.Wait()
		close(start)
		done.Wait()
		if results[0].Code == 422 {
			results[0], results[1] = results[1], results[0]
		}
		var rejected c.Error
		if results[0].Code != 201 || results[1].Code != 422 || json.Unmarshal(results[1].Body.Bytes(), &rejected) != nil || rejected.Code != "saved_query_quota" {
			t.Fatalf("expected one saved query and one quota rejection, got HTTP %d and %d", results[0].Code, results[1].Code)
		}
		var count int
		const countOwned = "SELECT COUNT(*) FROM af_data_saved_queries WHERE tenant_id=? AND user_id=?"
		if err := db.QueryRowContext(t.Context(), sourceBind(driver, countOwned), tenant, user).Scan(&count); err != nil || count != c.MaxSavedQueries {
			t.Fatal("unexpected saved query count after simultaneous admission")
		}
		browser(t, tenant, c.NewID()).create(inputs[0])
	})
}
