package data

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLManagedRecordNotifications(t *testing.T) {
	testManagedRecordNotifications(t, "mysql")
}

func TestPostgreSQLManagedRecordNotifications(t *testing.T) {
	testManagedRecordNotifications(t, "postgresql")
}

func newManagedNoticeClients(t *testing.T, driver string) (*managedMutationTest, *managedMutationTest, *managedMutationTest) {
	t.Helper()
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	createManagedReadTable(t, engine, d)
	db, postgres := engine.DB(), driver == "postgresql"
	// Both tenants have a ready gate for the same physical table.
	other := d
	other.TenantID = c.NewID()
	const gate = `INSERT INTO af_data_gates
		(tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature)
		VALUES (?,?,?,'',?,'ready',?,?)`
	if _, err := db.ExecContext(t.Context(), managedSQL(gate, postgres), other.TenantID, other.ID,
		digest(other), c.NewID(), string(mustMutationJSON(t, other)), storageSignature(other)); err != nil {
		t.Fatalf("create foreign notification gate: %T", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_comment_reply_reads", "af_data_record_comments", "af_data_record_notices",
			"af_data_record_follows", "af_data_record_history", "af_data_outbox", "af_data_idempotency", "af_data_write_receipts"} {
			stmt := "DELETE FROM " + table + " WHERE tenant_id IN (?,?) AND schema_id=?"
			if _, err := db.ExecContext(ctx, managedSQL(stmt, postgres), d.TenantID, other.TenantID, d.ID); err != nil {
				t.Errorf("clean up notification fixture in %s: %T", table, err)
			}
		}
		const remove = "DELETE FROM af_data_gates WHERE tenant_id=? AND definition_id=?"
		if _, err := db.ExecContext(ctx, managedSQL(remove, postgres), other.TenantID, other.ID); err != nil {
			t.Error("clean up foreign notification gate")
		}
	})

	models := map[string]c.Definition{d.TenantID: d, other.TenantID: other}
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model, ok := models[r.Header.Get("X-Tenant-ID")]
		if !ok || r.Method != "GET" || r.URL.Path != "/metadata/definitions/"+model.ID {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, c.CurrentDefinition{Definition: model, ETag: digest(model), Status: "active"})
	}))
	t.Cleanup(meta.Close)
	client := func(model c.Definition, subject string) *managedMutationTest {
		return &managedMutationTest{t: t, db: db, postgres: postgres, d: model,
			p:        c.Principal{TenantID: model.TenantID, Subject: subject},
			decision: c.Decision{Allow: true, State: c.NewID(), ReadFields: []string{"*"}, WriteFields: []string{"*"}}}
	}
	reader, editor := client(d, c.NewID()), client(d, c.NewID())
	foreign := client(other, reader.p.Subject)
	clients := []*managedMutationTest{reader, editor, foreign}
	app := NewHandler(Config{Engine: engine, MetadataURL: meta.URL, ServiceToken: c.NewID(), CursorSecret: c.NewID(),
		Authorizer: authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			for _, f := range clients {
				if p.TenantID == f.p.TenantID && p.Subject == f.p.Subject && req.ResourceID == f.d.ID {
					return f.decision, nil
				}
			}
			return c.Decision{}, nil
		})})
	for _, f := range clients {
		f.app = app
	}
	return reader, editor, foreign
}

func testManagedRecordNotifications(t *testing.T, driver string) {
	f, editor, foreign := newManagedNoticeClients(t, driver)
	inbox := func(client *managedMutationTest, method, suffix string, status int) *httptest.ResponseRecorder {
		t.Helper()
		ctx := platform.WithPrincipal(t.Context(), client.p)
		r := httptest.NewRequestWithContext(ctx, method, "/data/inbox/notifications"+suffix, nil)
		w := httptest.NewRecorder()
		client.app.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s notification returned HTTP %d, want %d", method, w.Code, status)
		}
		if status < 300 && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("notification response can be cached")
		}
		return w
	}
	list := func(client *managedMutationTest, size int, unread int64) c.RecordNoticePage {
		t.Helper()
		page := mutationDecode[c.RecordNoticePage](t, inbox(client, "GET", "", 200))
		if len(page.Data) != size || page.Unread == nil || !page.Unread.Exact || page.Unread.Count != unread {
			t.Fatalf("got %d notices, summary %+v, want %d notices and %d unread", len(page.Data), page.Unread, size, unread)
		}
		return page
	}
	row := f.create("follow")
	path := "/" + row.ID
	follow := path + "/follow"
	checkFollow := func(client *managedMutationTest, want bool) {
		t.Helper()
		state := mutationDecode[c.RecordFollow](t, client.call("GET", follow, nil, "", 200))
		if state.Following != want {
			t.Fatalf("following = %v, want %v", state.Following, want)
		}
	}
	update := func(client *managedMutationTest, value string) {
		t.Helper()
		body := c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw(value)}}
		row = client.instance(client.call("PATCH", path, body, strconv.Quote(row.ETag), 200))
	}
	checkFollow(f, false)
	for range 2 {
		f.call("PUT", follow, nil, "", 204)
	}
	checkFollow(f, true)
	checkFollow(editor, false)
	foreign.call("PUT", follow, nil, "", 404)
	upsert := c.UpsertRequest{Match: c.WriteMatch{ID: row.ID}, Values: mutationValues("foreign"), IdempotencyKey: c.NewID()}
	if got := mutationDecode[c.WriteResult](t, foreign.call("POST", "/upsert", upsert, "", 201)); got.ID != row.ID {
		t.Fatal("expected the same record ID in both tenants")
	}
	checkFollow(foreign, false)
	update(f, "own")
	list(f, 0, 0)
	update(editor, "edited")
	list(editor, 0, 0)
	list(foreign, 0, 0)
	notice := list(f, 1, 1).Data[0]
	if notice.Kind != recordUpdateNoticeKind || notice.Read || notice.SchemaID != row.SchemaID || notice.RecordID != row.ID ||
		notice.Delivery == nil || notice.Delivery.Channel != "inbox" || notice.Delivery.Status != "delivered" || notice.Delivery.At != notice.At {
		t.Fatal("expected one unread update for the followed record")
	}
	target := "/" + row.SchemaID + path + "/"
	mark := "/" + notice.Kind + target + notice.ID
	inbox(editor, "PUT", mark, 404)
	inbox(foreign, "PUT", mark, 404)
	inbox(f, "PUT", "/"+accountMentionNoticeKind+target+notice.ID, 404)
	allowed := f.decision
	f.decision.RowFilter = &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("hidden")}
	list(f, 0, 0)
	inbox(f, "PUT", mark, 404)
	f.call("DELETE", follow, nil, "", 404)
	f.decision = c.Decision{Allow: false}
	list(f, 0, 0)
	inbox(f, "PUT", mark, 403)
	f.decision = allowed
	checkFollow(f, true)
	list(f, 1, 1)
	for range 2 {
		inbox(f, "PUT", mark, 204)
	}
	if got := list(f, 1, 0).Data[0]; !got.Read || got.ID != notice.ID {
		t.Fatal("read update missing from notification history")
	}
	for range 2 {
		f.call("DELETE", follow, nil, "", 204)
	}
	checkFollow(f, false)
	update(editor, "after-unfollow")
	list(f, 1, 0)

	// A field-scoped notification disappears independently of the record's
	// update history, including from the unread count.
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(t.Context(), managedSQL(stmt, f.postgres), args...); err != nil {
			t.Fatalf("seed notification: %T, SQL state %s", err, postgresErrorCode(err))
		}
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	mention := c.NewID()
	exec(`INSERT INTO af_data_record_notices (tenant_id,subject_id,id,schema_id,entity_id,created_at,kind,field_id)
		VALUES (?,?,?,?,?,?,?,?)`, f.p.TenantID, f.p.Subject, mention, row.SchemaID, row.ID, at, accountMentionNoticeKind, testFieldDept)
	markMention := "/" + accountMentionNoticeKind + target + mention
	f.decision.ReadFields = []string{testFieldCode}
	if got := list(f, 1, 0).Data[0]; got.ID != notice.ID {
		t.Fatal("field revocation did not hide the mention")
	}
	if denied := mutationDecode[c.Error](t, inbox(f, "PUT", markMention, 403)); denied.Code != "forbidden" || denied.Message != "无权读取通知关联的属性" {
		t.Fatal("missing the field access error for a restricted notification")
	}
	f.decision = allowed
	list(f, 2, 1)
	inbox(f, "PUT", markMention, 204)

	// Seed existing replies at one timestamp to exercise the combined inbox's
	// cursor tie-breakers without depending on comment creation support.
	const comment = `INSERT INTO af_data_record_comments
		(tenant_id,schema_id,entity_id,id,author,parent_id,body,created_at,etag) VALUES (?,?,?,?,?,?,?,?,?)`
	parent := c.NewID()
	exec(comment, f.p.TenantID, row.SchemaID, row.ID, parent, f.p.Subject, "", "parent", at, c.NewID())
	for range replyInboxBatch {
		exec(comment, f.p.TenantID, row.SchemaID, row.ID, c.NewID(), editor.p.Subject, parent, "reply", at, c.NewID())
	}
	first := list(f, replyInboxBatch, replyInboxBatch)
	if first.NextCursor == "" {
		t.Fatal("missing mixed notification cursor")
	}
	cursor := "?cursor=" + url.QueryEscape(first.NextCursor)
	inbox(foreign, "GET", cursor, 422)
	second := mutationDecode[c.RecordNoticePage](t, inbox(f, "GET", cursor, 200))
	if len(second.Data) != 2 || second.NextCursor != "" || second.Unread != nil {
		t.Fatal("invalid notification continuation")
	}
	replies := map[string]bool{}
	var replyID string
	for _, n := range append(first.Data, second.Data...) {
		if n.Kind == commentReplyNoticeKind {
			replies[n.ID] = true
			replyID = n.ID
		}
	}
	if len(replies) != replyInboxBatch {
		t.Fatal("missing or duplicate replies across notification pages")
	}
	for range 2 {
		inbox(f, "PUT", "/"+commentReplyNoticeKind+target+replyID, 204)
	}
	list(f, replyInboxBatch, replyInboxBatch-1)
	unread := mutationDecode[struct{ Unread int }](t, f.call("GET", path+"/comment-replies", nil, "", 200))
	if unread.Unread != replyInboxBatch-1 {
		t.Fatal("record replies disagree with the notification summary")
	}
	f.call("PUT", follow, nil, "", 204)
	f.call("DELETE", path, nil, strconv.Quote(row.ETag), 204)
	list(f, 0, 0)
	for _, table := range []string{"af_data_record_follows", "af_data_record_notices", "af_data_comment_reply_reads"} {
		if f.count("SELECT COUNT(*) FROM "+table+" WHERE "+commentScope, f.p.TenantID, row.SchemaID, row.ID) != 0 {
			t.Fatalf("deleted record retained notification state in %s", table)
		}
	}
}
