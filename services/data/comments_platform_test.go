package data

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedComments(t *testing.T) {
	testManagedComments(t, "mysql")
}

func TestPostgreSQLManagedComments(t *testing.T) {
	testManagedComments(t, "postgresql")
}

func testManagedComments(t *testing.T, driver string) {
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	createManagedReadTable(t, engine, d)
	meta := newTransactionLinkFixture(t)
	meta.p = c.Principal{TenantID: d.TenantID, Subject: c.NewID()}
	meta.definitions[d.ID] = c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"}
	lifecycle := testDefinition()
	lifecycle.TenantID, lifecycle.ID = d.TenantID, c.NewID()
	lifecycle.Schema.Lifecycle = &c.SchemaLifecycle{}
	meta.definitions[lifecycle.ID] = c.CurrentDefinition{Definition: lifecycle, ETag: digest(lifecycle), Status: "active"}
	cfg := meta.h.cfg
	cfg.Engine, cfg.HTTPClient, cfg.ServiceToken = engine, meta.h.client, c.NewID()
	app := NewHandler(cfg)
	client := func(t *testing.T) *managedMutationTest {
		return &managedMutationTest{t: t, db: engine.DB(), postgres: driver == "postgresql", d: d, p: meta.p, app: app}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_comment_reply_reads", "af_data_record_comments", "af_data_record_history", "af_data_outbox", "af_data_idempotency", "af_data_write_receipts"} {
			stmt := "DELETE FROM " + table + " WHERE tenant_id=? AND schema_id=?"
			if _, err := engine.DB().ExecContext(ctx, sourceBind(driver, stmt), d.TenantID, d.ID); err != nil {
				t.Errorf("clean up comments fixture in %s: %T", table, err)
			}
		}
	})

	t.Run("ThreadAndDelete", func(t *testing.T) {
		f := client(t)
		row, other := f.create("A"), f.create("B")
		path := "/" + row.ID + "/comments"
		otherPath := "/" + other.ID + "/comments"
		post := func(input map[string]string, status int) c.RecordComment {
			t.Helper()
			w := f.call("POST", path, input, "", status)
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("comment response must not be cached")
			}
			return mutationDecode[c.RecordComment](t, w)
		}
		req := map[string]string{"requestId": c.NewID(), "body": "  首条评论  "}
		parent := post(req, 201)
		if parent.ID != req["requestId"] || parent.Author != f.p.Subject || parent.Body != "首条评论" || parent.ParentID != "" ||
			parent.ETag == "" || !parent.Editable || post(req, 200) != parent {
			t.Fatal("comment creation or replay changed the original response")
		}
		req["body"] = "不同内容"
		f.call("POST", path, req, "", 409)
		replyInput := map[string]string{"requestId": c.NewID(), "parentId": parent.ID, "body": "回复"}
		f.p.Subject = c.NewID()
		f.call("POST", otherPath, replyInput, "", 404)
		f.call("GET", otherPath+"?cursor="+parent.ID, nil, "", 422)
		reply := post(replyInput, 201)
		if reply.ID != replyInput["requestId"] || reply.ParentID != parent.ID || reply.Author != f.p.Subject ||
			reply.Body != "回复" || !reply.Editable || reply.ETag == "" || post(replyInput, 200) != reply {
			t.Fatal("reply creation or replay lost its author, parent or identity")
		}
		edit := map[string]string{"body": "修改后"}
		tag := strconv.Quote(parent.ETag)
		f.call("PATCH", path+"/"+parent.ID, edit, tag, 404)
		f.p.Subject = parent.Author
		f.call("PATCH", path+"/"+parent.ID, edit, "", 428)
		f.call("PATCH", path+"/"+parent.ID, edit, tag, 204)
		f.call("PATCH", path+"/"+parent.ID, edit, tag, 412)
		page := mutationDecode[c.RecordCommentPage](t, f.call("GET", path, nil, "", 200))
		if !page.CanPost || page.NextCursor != "" || len(page.Data) != 2 || page.Data[0].ID == page.Data[1].ID {
			t.Fatal("unexpected thread permissions or size")
		}
		// Creation times can tie at microsecond precision.
		for _, item := range page.Data {
			if item.ID == parent.ID {
				if item.Body != edit["body"] || item.ETag == "" || item.ETag == parent.ETag || item.CreatedAt != parent.CreatedAt || !item.Editable {
					t.Fatal("editing did not preserve creation time and rotate the comment ETag")
				}
			} else if item.ID != reply.ID || item.ParentID != parent.ID || item.Author != reply.Author || item.Editable {
				t.Fatal("reply was detached or editable by the parent author")
			}
		}

		// Seed an acknowledgement independently of the inbox HTTP handlers.
		const mark = "INSERT INTO af_data_comment_reply_reads (tenant_id,schema_id,entity_id,reply_id,subject_id) VALUES (?,?,?,?,?)"
		if _, err := f.db.ExecContext(t.Context(), sourceBind(driver, mark), d.TenantID, d.ID, row.ID, reply.ID, parent.Author); err != nil {
			t.Fatalf("seed reply acknowledgement: %T", err)
		}
		f.call("POST", otherPath, req, "", 201)
		f.call("DELETE", "/"+row.ID, nil, strconv.Quote(row.ETag), 204)
		f.call("GET", path, nil, "", 404)
		f.call("POST", path, replyInput, "", 404)
		for _, table := range []string{"af_data_comment_reply_reads", "af_data_record_comments"} {
			if f.count("SELECT COUNT(*) FROM "+table+" WHERE "+commentScope, d.TenantID, d.ID, row.ID) != 0 {
				t.Fatalf("deleted record retained rows in %s", table)
			}
		}
		if got := mutationDecode[c.RecordCommentPage](t, f.call("GET", otherPath, nil, "", 200)); len(got.Data) != 1 || got.Data[0].ID != parent.ID {
			t.Fatal("deletion affected a different record with the same comment ID")
		}
	})

	t.Run("Authorization", func(t *testing.T) {
		f := client(t)
		row := f.create("permissions")
		path := "/" + row.ID + "/comments"
		req := map[string]string{"requestId": c.NewID(), "body": "原始评论"}
		parent := mutationDecode[c.RecordComment](t, f.call("POST", path, req, "", 201))
		allow := meta.authorize
		defer func() { meta.authorize = allow }()
		hide := &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D2")}
		restricted := "instance.patch"
		meta.authorize = func(req c.AuthorizationRequest) c.Decision {
			decision := allow(req)
			if req.Operation == restricted {
				decision.RowFilter = hide
			}
			return decision
		}
		page := mutationDecode[c.RecordCommentPage](t, f.call("GET", path, nil, "", 200))
		if page.CanPost || len(page.Data) != 1 || page.Data[0].Editable {
			t.Fatal("author retained edit rights outside the patch row filter")
		}
		f.call("POST", path, req, "", 404)
		f.call("PATCH", path+"/"+parent.ID, map[string]string{"body": "不可编辑"}, strconv.Quote(parent.ETag), 404)
		restricted = "instance.read"
		f.call("GET", path, nil, "", 404)
		f.call("POST", path, req, "", 404)
		meta.authorize = func(req c.AuthorizationRequest) c.Decision {
			if req.Operation == restricted {
				return c.Decision{}
			}
			return allow(req)
		}
		f.call("GET", path, nil, "", 403)
		restricted = "instance.patch"
		f.call("POST", path, req, "", 403)
		page = mutationDecode[c.RecordCommentPage](t, f.call("GET", path, nil, "", 200))
		if page.CanPost || len(page.Data) != 1 || page.Data[0].Editable {
			t.Fatal("withdrawn patch permission still allowed comment edits")
		}

		// Revoke after admission. The reply and its request ID must roll back.
		checks := 0
		meta.authorize = func(req c.AuthorizationRequest) c.Decision {
			if req.Operation == "instance.patch" {
				checks++
				if checks > 1 {
					return c.Decision{}
				}
			}
			return allow(req)
		}
		reply := map[string]string{"requestId": c.NewID(), "parentId": parent.ID, "body": "重新授权"}
		f.call("POST", path, reply, "", 403)
		meta.authorize = allow
		page = mutationDecode[c.RecordCommentPage](t, f.call("GET", path, nil, "", 200))
		if len(page.Data) != 1 || page.Data[0] != parent {
			t.Fatal("revoked write changed the thread")
		}
		f.call("POST", path, reply, "", 201)
	})

	t.Run("Pagination", func(t *testing.T) {
		f := client(t)
		row := f.create("pages")
		path := "/" + row.ID + "/comments"
		at := time.Date(2026, 1, 1, 0, 0, 0, 123456000, time.UTC)
		ids := make([]string, commentPageSize+2)
		for i := range ids {
			ids[i] = c.NewID()
		}
		// One tie spans the cursor. The last comment sorts first by ID alone.
		slices.Sort(ids)
		ids = append(ids[1:], ids[0])
		created := func(i int) time.Time {
			if i == len(ids)-1 {
				return at.Add(time.Microsecond)
			}
			return at
		}
		const insert = "INSERT INTO af_data_record_comments (tenant_id,schema_id,entity_id,id,author,parent_id,body,created_at,etag) VALUES (?,?,?,?,?,'',?,?,?)"
		for i, id := range ids {
			if _, err := f.db.ExecContext(t.Context(), sourceBind(driver, insert), d.TenantID, d.ID, row.ID, id, f.p.Subject, "分页", created(i), c.NewID()); err != nil {
				t.Fatalf("seed comment page: %T", err)
			}
		}
		first := mutationDecode[c.RecordCommentPage](t, f.call("GET", path, nil, "", 200))
		if len(first.Data) != commentPageSize || first.NextCursor != ids[commentPageSize-1] {
			t.Fatal("incorrect first page boundary")
		}
		second := mutationDecode[c.RecordCommentPage](t, f.call("GET", path+"?cursor="+first.NextCursor, nil, "", 200))
		if len(second.Data) != 2 || second.NextCursor != "" {
			t.Fatal("incorrect final page boundary")
		}
		for i, item := range slices.Concat(first.Data, second.Data) {
			if item.ID != ids[i] || item.CreatedAt != created(i).Format(time.RFC3339Nano) {
				t.Fatal("comment pagination lost stable order or timestamp precision")
			}
		}
	})

	if driver == "postgresql" {
		t.Run("Validation", func(t *testing.T) {
			f := client(t)
			path := "/" + f.create("validation").ID + "/comments"
			input := map[string]string{"requestId": c.NewID(), "body": "正文\x00内容"}
			if failure := mutationDecode[c.Error](t, f.call("POST", path, input, "", 422)); failure.Code != "invalid_comment" {
				t.Fatal("PostgreSQL NUL must be rejected before storing a comment")
			}
			input["body"] = "正文内容"
			f.call("POST", path, input, "", 201)

			// Unsupported models must be rejected before opening their record tables.
			f.d = lifecycle
			if failure := mutationDecode[c.Error](t, f.call("GET", path, nil, "", 422)); failure.Code != "unsupported_lifecycle" {
				t.Fatal("PostgreSQL admitted a lifecycle model for comment reads")
			}
			if failure := mutationDecode[c.Error](t, f.call("POST", path, input, "", 422)); failure.Code != "unsupported_lifecycle" {
				t.Fatal("PostgreSQL admitted a lifecycle model for comment writes")
			}
		})
	}
}
