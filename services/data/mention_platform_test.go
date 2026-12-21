package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedWriteMentions(t *testing.T) {
	testManagedWriteMentions(t, "mysql")
}

func TestPostgreSQLManagedWriteMentions(t *testing.T) {
	testManagedWriteMentions(t, "postgresql")
}

func testManagedWriteMentions(t *testing.T, driver string) {
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	createManagedReadTable(t, engine, d)
	f := &managedMutationTest{
		t: t, db: engine.DB(), postgres: driver == "postgresql", d: d,
		p:        c.Principal{TenantID: d.TenantID, Subject: c.NewID()},
		decision: c.Decision{Allow: true, ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: c.NewID()},
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_record_notices", "af_data_record_history", "af_data_outbox", "af_data_idempotency"} {
			stmt := "DELETE FROM " + table + " WHERE tenant_id=? AND schema_id=?"
			if _, err := f.db.ExecContext(ctx, managedSQL(stmt, f.postgres), d.TenantID, d.ID); err != nil {
				t.Error("could not clean up managed mention effects")
			}
		}
	})

	// Recipients are processed in ID order. The field denial must come after
	// the first notice insert to exercise rollback of a partial delivery.
	recipient, restricted := c.NewID(), c.NewID()
	if recipient > restricted {
		recipient, restricted = restricted, recipient
	}
	blocked, token := c.NewID(), c.NewID()
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/metadata/definitions/"+d.ID && r.Header.Get("X-Tenant-ID") == d.TenantID:
			writeJSON(w, 200, c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"})
		case r.Method == "POST" && r.URL.Path == "/internal/identity/mention-targets":
			var check c.MentionTargetCheck
			if json.NewDecoder(r.Body).Decode(&check) != nil || check.Actor.TenantID != d.TenantID || check.Actor.Subject != f.p.Subject {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch {
			case slices.Equal(check.TargetIDs, []string{blocked}):
				w.WriteHeader(http.StatusForbidden)
			case slices.Equal(check.TargetIDs, []string{recipient}), slices.Equal(check.TargetIDs, []string{recipient, restricted}):
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(meta.Close)
	f.app = NewHandler(Config{Engine: engine, MetadataURL: meta.URL, ServiceToken: token,
		Authorizer: authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			if p.TenantID != d.TenantID || req.ResourceID != d.ID {
				return c.Decision{}, nil
			}
			if p.Subject == f.p.Subject {
				return f.decision, nil
			}
			if req.Operation != "instance.read" || (p.Subject != recipient && p.Subject != restricted) {
				t.Error("unexpected recipient authorization")
				return c.Decision{}, nil
			}
			read := c.Decision{Allow: true, State: f.decision.State, ReadFields: []string{testFieldDept},
				RowFilter: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("mention")}}
			if p.Subject == restricted {
				read.ReadFields = []string{testFieldCode}
			}
			return read, nil
		})})

	link := func(id string) string { return "[@用户](#onto-mention-account-" + id + ")" }
	patch := func(text string) c.WriteRequest {
		return c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw(text)}}
	}
	const notices = "SELECT COUNT(*) FROM af_data_record_notices WHERE tenant_id=? AND schema_id=?"
	const forbidden = "mention_target_forbidden"
	// A rejected create has no committed record to attach a failure to.
	create := c.WriteRequest{Values: mutationValues("mention"), IdempotencyKey: c.NewID()}
	create.Values[testFieldDept] = raw(link(blocked))
	if mutationDecode[c.Error](t, f.call("POST", "", create, "", 403)).Code != forbidden {
		t.Fatal("expected recipient rejection on create")
	}
	f.effects(0, 0, 0, 0)
	if f.count(notices, d.TenantID, d.ID) != 0 {
		t.Fatal("rejected create left an orphan notice")
	}

	row := f.create("mention")
	path := "/" + row.ID
	for i, text := range []string{link(blocked), link(recipient) + " " + link(restricted)} {
		w := f.call("PATCH", path, patch(text), strconv.Quote(row.ETag), 403)
		if mutationDecode[c.Error](t, w).Code != forbidden {
			t.Fatal("expected recipient rejection on update")
		}
		actual := f.instance(f.call("GET", path, nil, "", 200))
		if actual.ETag != row.ETag || !bytes.Equal(actual.Values[testFieldDept], row.Values[testFieldDept]) {
			t.Fatal("failed delivery changed the record")
		}
		f.effects(1, 1, 1, 0)
		// The failure is recorded for the author in a separate transaction.
		if f.count(notices, d.TenantID, d.ID) != i+1 ||
			f.count(notices+" AND entity_id=? AND subject_id=? AND kind=? AND failure_code=? AND is_read=true AND field_id=''",
				d.TenantID, d.ID, row.ID, f.p.Subject, mentionFailureKind, forbidden) != i+1 {
			t.Fatal("expected only read delivery failures for the author")
		}
	}

	text := link(recipient) + " " + link(recipient) + " " + link(f.p.Subject)
	for i, value := range []string{text, "编辑 " + text} {
		next := f.instance(f.call("PATCH", path, patch(value), strconv.Quote(row.ETag), 200))
		if next.ID != row.ID || next.ETag == row.ETag || !bytes.Equal(next.Values[testFieldDept], raw(value)) {
			t.Fatal("successful mention did not revise the record")
		}
		f.effects(1, 2+i, 1, 0)
		if f.count(notices, d.TenantID, d.ID) != 3 ||
			f.count(notices+" AND entity_id=? AND subject_id=? AND kind=? AND field_id=? AND is_read=false AND failure_code=''",
				d.TenantID, d.ID, row.ID, recipient, accountMentionNoticeKind, testFieldDept) != 1 {
			t.Fatal("expected one unread field notice despite repeated, existing and self mentions")
		}
		row = next
	}
}
