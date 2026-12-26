package data

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

// Keep the publication and browser requests on the same handler. Metadata
// can switch each model independently while a search cursor is outstanding.
type fulltextFixture struct {
	*pgAdditionClient
	engine *storage.Engine
	models sync.Map
	query  func(string) c.Decision
}

func newPGFulltextFixture(t *testing.T) *fulltextFixture {
	return newFulltextFixture(t, "postgresql")
}

func newFulltextFixture(t *testing.T, driver string, configure ...func(*Config)) *fulltextFixture {
	t.Helper()
	f := &fulltextFixture{
		pgAdditionClient: &pgAdditionClient{t: t, tenant: c.NewID(), service: c.NewID(), cookie: digest(c.NewID()), csrf: digest(c.NewID())},
		engine:           isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_MANAGED_TEST_DSN"),
	}
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+f.service || r.Header.Get("X-Tenant-ID") != f.tenant {
			w.WriteHeader(403)
			return
		}
		current, ok := f.models.Load(r.URL.Path)
		if !ok {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, current)
	}))
	t.Cleanup(meta.Close)
	user := c.User{ID: c.NewID(), TenantID: f.tenant, Enabled: true}
	checker := transactionSessionFunc(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		if check.Token != f.cookie {
			return c.Session{}, nil
		}
		return c.Session{User: user, CSRFToken: f.csrf, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	auth := authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if _, ok := f.models.Load("/metadata/definitions/" + req.ResourceID); !ok || p.TenantID != f.tenant || p.Subject != user.ID {
			return c.Decision{}, nil
		}
		if req.Operation == "instance.query" && f.query != nil {
			return f.query(req.ResourceID), nil
		}
		return c.Decision{Allow: true, State: "fulltext", ReadFields: []string{"*"}, WriteFields: []string{"*"}}, nil
	})
	cfg := Config{Engine: f.engine, MetadataURL: meta.URL, ServiceToken: f.service, SessionChecker: checker, Authorizer: auth, CursorSecret: c.NewID()}
	for _, apply := range configure {
		apply(&cfg)
	}
	f.app = ProtectResources(platform.ProtectSessionRoutes(f.service, false, checker, NewHandler(cfg)))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_record_notices", "af_data_record_follows", "af_data_record_history",
			"af_data_outbox", "af_data_write_receipts", "af_data_idempotency", "af_data_schema_migrations", "af_data_gates"} {
			if _, err := f.engine.DB().ExecContext(ctx, sourceBind(driver, "DELETE FROM "+table+" WHERE tenant_id=?"), f.tenant); err != nil {
				t.Errorf("clean up %s: %T", table, err)
			}
		}
	})
	return f
}

type fulltextModel struct {
	c.Definition
	title, body, private string
}

func (f *fulltextFixture) model(category, name string) fulltextModel {
	m := fulltextModel{title: c.NewID(), body: c.NewID(), private: c.NewID()}
	m.Definition = c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: category, GroupID: c.NewID(), Kind: c.KindSchema, Name: name,
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: m.title, Name: "标题", DataType: "string", Required: true},
			{ID: m.body, Name: "正文", DataType: "longtext", Nullable: true},
			{ID: m.private, Name: "备注", DataType: "text", Nullable: true},
		}, Indexes: []c.Index{
			{ID: c.NewID(), Name: "正文全文", Type: "fulltext", FieldIDs: []string{m.body}},
			{ID: c.NewID(), Name: "备注全文", Type: "fulltext", FieldIDs: []string{m.private}},
		}}}
	return m
}

func (f *fulltextFixture) setCurrent(d c.Definition, status string) {
	f.models.Store("/metadata/definitions/"+d.ID, c.CurrentDefinition{Definition: d, ETag: digest(d), Status: status})
}

func (f *fulltextFixture) publishModel(d c.Definition, previous string) c.PrepareRequest {
	f.t.Helper()
	req := c.PrepareRequest{Definition: d, OperationID: c.NewID(), Digest: digest(d), PreviousDigest: previous}
	plan := f.publish("preview", req, 200, "preview")
	applied := f.publish("prepare", req, 200, "prepared")
	if previous == "" {
		f.t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			target := quote(tableName(d.ID))
			if f.engine.Capabilities().Driver == "postgresql" {
				target = "public." + pgManagedIdent(tableName(d.ID))
			}
			if _, err := f.engine.DB().ExecContext(ctx, "DROP TABLE IF EXISTS "+target); err != nil {
				f.t.Errorf("clean up fulltext table: %T", err)
			}
		})
	} else {
		f.reject(c.SearchRequest{Text: "知识", SchemaIDs: []string{d.ID}, Limit: 1}, 409, "mapping_unavailable")
	}
	if f.engine.Capabilities().Driver == "postgresql" && (!slices.Equal(plan, applied) || !strings.Contains(strings.Join(plan, " "), "USING gin (public.af_data_bigrams(")) {
		f.t.Fatal("fulltext preparation did not apply the previewed bigram index")
	}
	f.setCurrent(d, "active")
	f.publish("activate", req, 200, "ready")
	return req
}

func (f *fulltextFixture) insert(m fulltextModel, title string, body, private any) c.Instance {
	f.t.Helper()
	req := c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{
		m.title: raw(title), m.body: raw(body), m.private: raw(private),
	}}
	return mutationDecode[c.Instance](f.t, f.call("POST", "/data/schemas/"+m.ID+"/instances", req, "", 201))
}

func (f *fulltextFixture) search(req c.SearchRequest) c.SearchResult {
	f.t.Helper()
	w := f.call("POST", "/data/search", req, "", 200)
	if w.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatal("search response must not be cached")
	}
	if strings.Contains(w.Body.String(), "<script>") || strings.Contains(w.Body.String(), "摘要外") {
		f.t.Fatal("response contains raw markup or text outside the snippet")
	}
	result := mutationDecode[c.SearchResult](f.t, w)
	if result.HasMore != (result.NextCursor != "") || len(result.Data) > req.Limit || result.HasMore && len(result.Data) != req.Limit {
		f.t.Fatal("inconsistent page size or continuation")
	}
	return result
}

func (f *fulltextFixture) reject(req c.SearchRequest, status int, code string) {
	f.t.Helper()
	w := f.call("POST", "/data/search", req, "", status)
	failure := mutationDecode[struct {
		c.Error
		Data, NextCursor json.RawMessage
	}](f.t, w)
	if failure.Code != code {
		f.t.Fatalf("search returned %q, want %q", failure.Code, code)
	}
	if w.Header().Get("Cache-Control") != "no-store" || failure.Data != nil || failure.NextCursor != nil {
		f.t.Fatal("search rejection was cacheable or returned partial results")
	}
}

func (f *fulltextFixture) expectHits(req c.SearchRequest, field string, ids ...string) {
	f.t.Helper()
	result := f.search(req)
	if result.HasMore || len(result.Data) != len(ids) {
		f.t.Fatalf("search %q: got %d hits (more=%t), want %d", req.Text, len(result.Data), result.HasMore, len(ids))
	}
	slices.Sort(ids)
	for i, hit := range result.Data {
		if hit.SchemaID != req.SchemaIDs[0] || hit.ID != ids[i] || len(hit.Fields) != 1 || hit.Fields[0].FieldID != field {
			f.t.Fatalf("search %q: unexpected model, row or field at position %d", req.Text, i)
		}
	}
}

func TestPostgreSQLFulltextPublicationSearchAndAuthorization(t *testing.T) {
	f := newPGFulltextFixture(t)
	m := f.model(c.NewID(), "知识条目")
	initial := f.publishModel(m.Definition, "")
	first := f.insert(m, "首篇记录", "知识图谱的应用", "知识图谱保密内容")
	second := f.insert(m, "次篇记录", "学习知识图谱", nil)
	hidden := f.insert(m, "隐藏", "知识图谱不可见", nil)
	secret := f.insert(m, "私有", "普通内容", "知识图谱仅备注命中")
	// A second tenant has an otherwise visible match in the same physical table.
	other := managedReadFixture{engine: f.engine, d: m.Definition}
	other.insert(t, c.NewID(), c.NewID(), map[string]any{m.title: "跨租户", m.body: "知识图谱"})

	req := c.SearchRequest{SchemaIDs: []string{m.ID}, CategoryID: m.CategoryID, Text: "知识图谱", Limit: 10}
	grant := c.Decision{Allow: true, State: "policy-1", ReadFields: []string{m.body}}
	f.query = func(string) c.Decision { return grant }
	f.expectHits(req, m.body, first.ID, second.ID, hidden.ID)
	// The row policy may use a field that the reader cannot see.
	grant.RowFilter = &c.Expression{Op: "ne", Field: m.title, Value: raw("隐藏")}
	f.expectHits(req, m.body, first.ID, second.ID)
	req.Limit = 1
	page := f.search(req)
	if !page.HasMore {
		t.Fatal("missing continuation for two authorized rows")
	}
	req.Cursor = page.NextCursor
	originalPage := req
	grant.State = "policy-2"
	f.reject(req, 422, "invalid_cursor")
	grant.State = "policy-1"
	grant.ReadFields = []string{m.private}
	f.reject(req, 422, "invalid_cursor")
	grant.ReadFields = []string{m.title}
	f.reject(req, 403, "search_unavailable")
	req.Cursor, req.Limit = "", 10
	grant.ReadFields = []string{m.private}
	f.expectHits(req, m.private, first.ID, secret.ID)
	grant.ReadFields = []string{m.body}

	path := "/data/schemas/" + m.ID + "/instances/"
	patch := c.WriteRequest{Values: map[string]json.RawMessage{m.body: raw("更新正文")}}
	f.call("PATCH", path+first.ID, patch, first.ETag, 200)
	f.expectHits(req, m.body, second.ID)
	req.Text = "更新正文"
	f.expectHits(req, m.body, first.ID)
	f.call("DELETE", path+second.ID, nil, second.ETag, 204)
	req.Text = "知识图谱"
	f.expectHits(req, m.body)

	req.Text = "首篇"
	grant.ReadFields = []string{m.title, m.body}
	f.expectHits(req, m.title)
	next := cloneMigrationDefinition(m.Definition)
	next.Schema.Indexes = append(next.Schema.Indexes, c.Index{ID: c.NewID(), Name: "标题全文", Type: "fulltext", FieldIDs: []string{m.title}})
	f.publishModel(next, initial.Digest)
	grant.ReadFields = []string{m.title}
	f.expectHits(req, m.title, first.ID)
	grant.ReadFields = []string{m.body}
	f.reject(originalPage, 422, "invalid_cursor")
	req.Text = "更新正文"
	f.expectHits(req, m.body, first.ID)

	// A policy change after the SQL read must discard the entire response.
	checks := 0
	f.query = func(string) c.Decision {
		checks++
		if checks > 1 {
			grant.State = "policy-3"
		}
		return grant
	}
	f.reject(req, 409, "authorization_changed")
}

func TestPostgreSQLFulltextTermsAndPagination(t *testing.T) {
	f := newPGFulltextFixture(t)
	category := c.NewID()
	a, b := f.model(category, "笔记"), f.model(category, "资料")
	if a.ID > b.ID {
		a, b = b, a
	}
	f.publishModel(a.Definition, "")
	f.publishModel(b.Definition, "")

	const phrase = "知识图谱 OntoApp"
	long := "摘要外开头" + strings.Repeat("资料📚", 500) + "<script>知识图谱</script> & OntoApp" + strings.Repeat("后文", 500) + "摘要外结尾"
	note := f.insert(a, "长文", long, "只有知识图谱")
	remark := f.insert(a, "仅备注", nil, "在 OntoApp 中查找知识图谱")
	article := f.insert(b, "正文命中", "从知识图谱到OntoApp", nil)
	both := f.insert(b, "两列命中", phrase, phrase)

	// All bigrams can be present without the original contiguous term.
	f.insert(a, "跨字段", "知识图谱", "OntoApp")
	f.insert(a, "标点分隔", "知识，图谱 OntoApp", nil)
	f.insert(a, "所有二字片段", "知识、识图、图谱 OntoApp", nil)
	f.insert(b, "字序打散", "图谱 识图 知识 OntoApp", nil)
	f.insert(b, phrase, nil, nil)
	lower := f.insert(a, "大小写", "知识图谱 ontoapp", nil)
	f.insert(a, "次数不足", "哈哈", nil)
	repeated := f.insert(a, "完整重复词", "哈哈哈", nil)
	single := c.SearchRequest{Text: "哈哈哈", SchemaIDs: []string{a.ID}, Limit: 10}
	f.expectHits(single, a.body, repeated.ID)
	single.Text = "知识图谱 ontoapp"
	f.expectHits(single, a.body, lower.ID)

	// Reverse the input model order and force a continuation both inside a
	// model and across the boundary. One row matching two fields is one hit.
	req := c.SearchRequest{Text: "知识图谱，OntoApp + 知识图谱", CategoryID: category, SchemaIDs: []string{b.ID, a.ID}, Limit: 1}
	firstIDs, secondIDs := []string{note.ID, remark.ID}, []string{article.ID, both.ID}
	slices.Sort(firstIDs)
	slices.Sort(secondIDs)
	var continuation c.SearchRequest
	ids := append(firstIDs, secondIDs...)
	for i, id := range ids {
		model := a
		if i >= len(firstIDs) {
			model = b
		}
		page := f.search(req)
		if len(page.Data) != 1 || page.HasMore != (i+1 < len(ids)) {
			t.Fatalf("wrong page length or continuation at position %d", i)
		}
		hit := page.Data[0]
		if hit.SchemaID != model.ID || hit.SchemaName != model.Name || hit.ID != id {
			t.Fatalf("unexpected row or model at position %d", i)
		}
		fields := map[string]string{model.body: "正文"}
		if id == remark.ID {
			delete(fields, model.body)
		}
		if id == remark.ID || id == both.ID {
			fields[model.private] = "备注"
		}
		for _, field := range hit.Fields {
			if name, ok := fields[field.FieldID]; !ok || field.Name != name {
				t.Fatal("duplicate, non-matching or incorrectly labelled field")
			}
			delete(fields, field.FieldID)
			var snippet strings.Builder
			var matches []string
			for _, fragment := range field.Fragments {
				snippet.WriteString(fragment.Text)
				if fragment.Match {
					matches = append(matches, fragment.Text)
				}
			}
			slices.Sort(matches)
			if !slices.Equal(matches, []string{"OntoApp", "知识图谱"}) || utf8.RuneCountInString(snippet.String()) > 320 {
				t.Fatal("incorrect highlights or oversized snippet")
			}
			if id == note.ID && (!strings.Contains(long, snippet.String()) || !strings.Contains(snippet.String(), "<script>知识图谱</script> & OntoApp")) {
				t.Fatal("long text snippet must preserve plain text around the match")
			}
		}
		if len(fields) != 0 {
			t.Fatal("omitted a matching field")
		}
		continuation = req
		req.Cursor = page.NextCursor
	}

	// The cursor is already in b, but a is still part of the search scope.
	f.setCurrent(a.Definition, "disabled")
	f.reject(continuation, 409, "definition_unavailable")
	f.setCurrent(a.Definition, "active")
	f.query = func(id string) c.Decision {
		return c.Decision{Allow: id != a.ID, State: "fulltext", ReadFields: []string{"*"}, WriteFields: []string{"*"}}
	}
	f.reject(continuation, 403, "forbidden")
	f.query = nil
	changed := continuation
	changed.Text = "知识图谱"
	f.reject(changed, 422, "invalid_cursor")
	changed = continuation
	changed.CategoryID = c.NewID()
	f.reject(changed, 422, "search_category_mismatch")

	// The first model has enough matches to fill the page by itself. An
	// unavailable second model must still fail the entire request.
	f.setCurrent(b.Definition, "disabled")
	f.reject(req, 409, "definition_unavailable")
}

func TestPostgreSQLFulltextLockConflict(t *testing.T) {
	f := newPGFulltextFixture(t)
	m := f.model(c.NewID(), "并发检索")
	f.publishModel(m.Definition, "")
	row := f.insert(m, "并发", "知识图谱", nil)
	ctx := t.Context()
	holder, err := f.engine.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err = holder.ExecContext(ctx, "LOCK TABLE ONLY public."+pgManagedIdent(tableName(m.ID))+" IN SHARE UPDATE EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	reader, err := f.engine.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	if _, err = reader.ExecContext(ctx, "SET LOCAL lock_timeout='50ms'"); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	writeError(w, verifyPostgresSearchTable(ctx, reader, m.Definition))
	if w.Code != 409 || mutationDecode[c.Error](t, w).Code != "transaction_conflict" {
		t.Fatal("lock timeout classified as a catalog failure")
	}
	if err = reader.Rollback(); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	writeError(w, verifyPostgresSearchTable(ctx, reader, m.Definition))
	if w.Code != 500 || mutationDecode[c.Error](t, w).Code != "storage_error" {
		t.Fatal("closed transaction classified as a catalog failure")
	}
	if err = holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	f.expectHits(c.SearchRequest{Text: "知识图谱", SchemaIDs: []string{m.ID}, Limit: 10}, m.body, row.ID)
}

func TestPostgreSQLFulltextIndexDrift(t *testing.T) {
	for _, kind := range []string{"missing", "btree", "wrong_field", "wrong_expression"} {
		t.Run(kind, func(t *testing.T) {
			f := newPGFulltextFixture(t)
			m := f.model(c.NewID(), "索引核对")
			m.Schema.Indexes = m.Schema.Indexes[:1]
			initial := f.publishModel(m.Definition, "")
			row := f.insert(m, "索引核对", "知识图谱", "其他内容")
			req := c.SearchRequest{Text: "知识图谱", SchemaIDs: []string{m.ID}, Limit: 10}
			f.expectHits(req, m.body, row.ID)

			spec, err := postgresManagedTable(m.Definition)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(spec.indexes, func(index pgManagedIndex) bool { return index.fulltext })
			if i < 0 {
				t.Fatal("missing managed fulltext index in the publication plan")
			}
			name := pgManagedIdent(spec.indexes[i].name)
			create := "CREATE INDEX " + name + " ON public." + pgManagedIdent(spec.name)
			column := pgManagedIdent(columnName(m.body))
			exec := func(stmt string) {
				t.Helper()
				if _, err := f.engine.DB().ExecContext(t.Context(), stmt); err != nil {
					t.Fatalf("could not set up index drift: %s", postgresErrorCode(err))
				}
			}
			exec("DROP INDEX public." + name)
			switch kind {
			case "btree":
				exec(create + " USING btree (" + column + ")")
			case "wrong_field":
				exec(create + " USING gin (public.af_data_bigrams(" + pgManagedIdent(columnName(m.private)) + "::text))")
			case "wrong_expression":
				exec(create + " USING gin (public.af_data_bigrams(lower(" + column + "::text)))")
			}
			f.reject(req, 409, "search_index_changed")
			for _, phase := range []string{"preview", "prepare"} {
				f.publish(phase, initial, 422, "physical_schema_changed")
			}
		})
	}
}
