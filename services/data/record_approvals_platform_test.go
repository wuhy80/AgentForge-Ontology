package data

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedRecordApprovals(t *testing.T) {
	testManagedRecordApprovals(t, "mysql")
}

func TestPostgreSQLManagedRecordApprovals(t *testing.T) {
	testManagedRecordApprovals(t, "postgresql")
}

func testManagedRecordApprovals(t *testing.T, driver string) {
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_WRITE_TEST_DSN")
	db, postgres := engine.DB(), driver == "postgresql"
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	createManagedReadTable(t, engine, d)
	rows := &managedReadFixture{engine: engine, d: d}
	other := d
	other.TenantID = c.NewID()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, tenant := range []string{d.TenantID, other.TenantID} {
			const remove = "DELETE FROM af_data_record_approvals WHERE tenant_id=? AND schema_id=?"
			if _, err := db.ExecContext(ctx, managedSQL(remove, postgres), tenant, d.ID); err != nil {
				t.Error("clean up record approvals")
			}
		}
		const gate = "DELETE FROM af_data_gates WHERE tenant_id=? AND definition_id=?"
		if _, err := db.ExecContext(ctx, managedSQL(gate, postgres), other.TenantID, other.ID); err != nil {
			t.Error("clean up second tenant gate")
		}
	})

	applicant, reviewer, outsider, token := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	var lifecycle, hideReviewer atomic.Bool
	var revokeAfter atomic.Int32
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/metadata/definitions/"+d.ID:
			current := d
			switch r.Header.Get("X-Tenant-ID") {
			case other.TenantID:
				current = other
			case d.TenantID:
				if lifecycle.Load() {
					s := *d.Schema
					s.Lifecycle = &c.SchemaLifecycle{}
					current.Schema = &s
				}
			default:
				w.WriteHeader(404)
				return
			}
			writeJSON(w, 200, c.CurrentDefinition{Definition: current, ETag: digest(current), Status: "active"})
		case r.Method == "POST" && r.URL.Path == "/internal/identity/mention-targets":
			var check c.MentionTargetCheck
			if json.NewDecoder(r.Body).Decode(&check) != nil || check.Actor.Subject != applicant ||
				(check.Actor.TenantID != d.TenantID && check.Actor.TenantID != other.TenantID) ||
				len(check.TargetIDs) != 1 || check.TargetIDs[0] != reviewer {
				w.WriteHeader(403)
				return
			}
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(meta.Close)
	app := NewHandler(Config{Engine: engine, MetadataURL: meta.URL, ServiceToken: token, HTTPClient: meta.Client(),
		Authorizer: authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			if (p.TenantID != d.TenantID && p.TenantID != other.TenantID) || req.ResourceID != d.ID {
				return c.Decision{}, nil
			}
			dec := allowed()
			dept := "D1"
			switch {
			case req.Operation == "instance.read" && (p.Subject == applicant || p.Subject == outsider):
				return dec, nil
			case req.Operation == "instance.read" && p.Subject == reviewer:
				if revokeAfter.Load() > 0 && revokeAfter.Add(-1) == 0 {
					return c.Decision{}, nil
				}
				if hideReviewer.Load() {
					dept = "D2"
				}
			case req.Operation == "instance.patch" && p.Subject == applicant:
			default:
				return c.Decision{}, nil
			}
			dec.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(dept)}
			return dec, nil
		})})
	actor := func(t *testing.T, tenant, subject string) *managedMutationTest {
		return &managedMutationTest{t: t, app: app, db: db, d: d, postgres: postgres, p: c.Principal{TenantID: tenant, Subject: subject}}
	}
	insert := func(t *testing.T, tenant, id, dept string) string {
		t.Helper()
		rows.insert(t, tenant, id, map[string]any{testFieldCode: id, testFieldDept: dept})
		return "/" + id + "/approvals"
	}
	history := func(f *managedMutationTest, path string, want int) []recordApproval {
		f.t.Helper()
		w := f.call("GET", path, nil, "", 200)
		page := mutationDecode[struct{ Data []recordApproval }](f.t, w).Data
		if page == nil || len(page) != want || w.Header().Get("Cache-Control") != "no-store" {
			f.t.Fatalf("unexpected approval page, got %d entries, want %d", len(page), want)
		}
		return page
	}
	submit := map[string]string{"assignee": reviewer}
	approve := map[string]string{"decision": "approve"}
	sendBack := map[string]string{"decision": "return", "note": "  请补充   "}

	t.Run("SubmitReturnApprove", func(t *testing.T) {
		author, voter := actor(t, d.TenantID, applicant), actor(t, d.TenantID, reviewer)
		reader := actor(t, d.TenantID, outsider)
		path := insert(t, d.TenantID, c.NewID(), "D1")
		author.call("POST", path, map[string]string{"assignee": applicant}, "", 422)
		author.call("POST", path, map[string]string{"assignee": outsider}, "", 403)
		author.call("POST", path, submit, "", 204)
		author.call("POST", path, submit, "", 409)
		task := history(author, path, 1)[0]
		if task.CanDecide || task.State != "pending" || task.Assignee != reviewer || task.SubmittedBy != applicant ||
			task.SubmittedAt.IsZero() || task.DecidedAt != nil || task.ETag == "" || !uuidPattern.MatchString(task.ID) ||
			task.CanRemind || task.RemindAfter != nil || task.AutoReminder != nil || task.RequiresDecisionETag {
			t.Fatal("invalid ordinary approval for applicant")
		}
		if view := history(voter, path, 1)[0]; !view.CanDecide || view.ETag != task.ETag || view.CanDelegate || view.CanTransfer {
			t.Fatal("invalid ordinary approval for reviewer")
		}
		target, tag := path+"/"+task.ID, strconv.Quote(task.ETag)
		history(reader, path, 0)
		reader.call("PUT", target, approve, tag, 404)
		author.call("PUT", target, approve, tag, 404)
		voter.call("PUT", target, map[string]string{"decision": "return"}, tag, 422)
		voter.call("PUT", target, approve, "W/"+tag, 412)
		voter.call("PUT", target, sendBack, tag, 204)
		voter.call("PUT", target, approve, tag, 412)
		voter.call("PUT", target, approve, "", 409)
		back := history(author, path, 1)[0]
		if back.ID != task.ID || back.State != "returned" || back.Note != "请补充" || back.DecidedAt == nil || back.ETag == task.ETag {
			t.Fatal("return did not preserve the decision and advance the ETag")
		}
		author.call("POST", path, submit, "", 204)
		resubmitted := func(f *managedMutationTest) recordApproval {
			t.Helper()
			page := history(f, path, 2)
			if page[0].ID == task.ID {
				page[0], page[1] = page[1], page[0]
			}
			if page[0].ID == task.ID || page[1].ID != task.ID || page[1].CanDecide || page[1].ETag != back.ETag {
				t.Fatal("resubmission changed the prior approval")
			}
			return page[0]
		}
		next := resubmitted(voter)
		if !next.CanDecide {
			t.Fatal("reviewer cannot decide the new task")
		}
		target = path + "/" + next.ID
		voter.call("PUT", target, approve, tag, 412)
		voter.call("PUT", target, approve, "", 204)
		final := resubmitted(author)
		if final.ID != next.ID || final.State != "approved" || final.DecidedAt == nil || final.Note != "" {
			t.Fatal("invalid approved history")
		}
	})

	t.Run("ConcurrentDecision", func(t *testing.T) {
		author, voter := actor(t, d.TenantID, applicant), actor(t, d.TenantID, reviewer)
		id := c.NewID()
		path := insert(t, d.TenantID, id, "D1")
		race := func(f *managedMutationTest, method, target, tag string, inputs [2]map[string]string) [2]int {
			t.Helper()
			var codes [2]int
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i, input := range inputs {
				body := mustMutationJSON(t, input)
				wg.Go(func() {
					<-start
					codes[i] = f.request(method, target, body, tag).Code
				})
			}
			close(start)
			wg.Wait()
			return codes
		}
		codes := race(author, "POST", path, "", [2]map[string]string{submit, submit})
		if codes != [2]int{204, 409} && codes != [2]int{409, 204} {
			t.Fatalf("unexpected concurrent submissions: %v", codes)
		}
		task := history(voter, path, 1)[0]
		codes = race(voter, "PUT", path+"/"+task.ID, strconv.Quote(task.ETag), [2]map[string]string{approve, sendBack})
		state, note := "approved", ""
		if codes == [2]int{412, 204} {
			state, note = "returned", "请补充"
		} else if codes != [2]int{204, 412} {
			t.Fatalf("unexpected concurrent decisions: %v", codes)
		}
		end := history(voter, path, 1)[0]
		if end.CanDecide || end.DecidedAt == nil || end.State != state || end.Note != note ||
			end.ETag != approvalETag(d.TenantID, d.ID, id, task.ID, reviewer, state, 1) {
			t.Fatal("concurrent decisions left inconsistent history")
		}
	})

	t.Run("RowAccessAndRollback", func(t *testing.T) {
		author, voter := actor(t, d.TenantID, applicant), actor(t, d.TenantID, reviewer)
		denied := insert(t, d.TenantID, c.NewID(), "D2")
		author.call("POST", denied, submit, "", 404)
		history(author, denied, 0)
		path := insert(t, d.TenantID, c.NewID(), "D1")
		t.Cleanup(func() {
			hideReviewer.Store(false)
			revokeAfter.Store(0)
		})
		hideReviewer.Store(true)
		w := author.call("POST", path, submit, "", 403)
		if mutationDecode[c.Error](t, w).Code != "mention_target_forbidden" {
			t.Fatal("recipient row access denial must not disclose the record")
		}
		hideReviewer.Store(false)
		// Lose read access at the final authorization check, after INSERT.
		revokeAfter.Store(2)
		author.call("POST", path, submit, "", 403)
		history(author, path, 0)
		author.call("POST", path, submit, "", 204)
		task := history(voter, path, 1)[0]
		target, tag := path+"/"+task.ID, strconv.Quote(task.ETag)
		hideReviewer.Store(true)
		voter.call("GET", path, nil, "", 404)
		voter.call("PUT", target, approve, tag, 404)
		hideReviewer.Store(false)
		// Likewise, an authorization failure after UPDATE must roll it back.
		revokeAfter.Store(2)
		voter.call("PUT", target, approve, tag, 403)
		if again := history(voter, path, 1)[0]; !again.CanDecide || again.ETag != task.ETag {
			t.Fatal("failed decision changed the pending approval")
		}
		voter.call("PUT", target, approve, tag, 204)
	})

	t.Run("TenantIsolation", func(t *testing.T) {
		// Both tenants have the same schema, record and participant IDs.
		const gate = "INSERT INTO af_data_gates(tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature) VALUES(?,?,?,'',?,'ready',?,?)"
		if _, err := db.ExecContext(t.Context(), managedSQL(gate, postgres), other.TenantID, other.ID,
			digest(other), c.NewID(), string(mustMutationJSON(t, other)), storageSignature(other)); err != nil {
			t.Fatalf("create second tenant gate: %T", err)
		}
		id := c.NewID()
		path := insert(t, d.TenantID, id, "D1")
		insert(t, other.TenantID, id, "D1")
		author, voter := actor(t, d.TenantID, applicant), actor(t, d.TenantID, reviewer)
		otherAuthor, otherVoter := actor(t, other.TenantID, applicant), actor(t, other.TenantID, reviewer)
		author.call("POST", path, submit, "", 204)
		task := history(voter, path, 1)[0]
		history(otherVoter, path, 0)
		otherVoter.call("PUT", path+"/"+task.ID, approve, strconv.Quote(task.ETag), 404)
		otherAuthor.call("POST", path, submit, "", 204)
		second := history(otherVoter, path, 1)[0]
		if second.ID == task.ID || second.ETag == task.ETag {
			t.Fatal("tenants shared an approval")
		}
		otherVoter.call("PUT", path+"/"+second.ID, approve, strconv.Quote(second.ETag), 204)
		if original := history(voter, path, 1)[0]; !original.CanDecide || original.ETag != task.ETag {
			t.Fatal("decision crossed tenant boundary")
		}
	})

	if postgres {
		t.Run("PostgreSQLGuards", func(t *testing.T) {
			author, voter := actor(t, d.TenantID, applicant), actor(t, d.TenantID, reviewer)
			id := c.NewID()
			path := insert(t, d.TenantID, id, "D1")
			lifecycle.Store(true)
			w := author.call("POST", path, submit, "", 422)
			if mutationDecode[c.Error](t, w).Code != "unsupported_lifecycle" {
				t.Fatal("lifecycle model was not rejected at admission")
			}
			lifecycle.Store(false)
			author.call("POST", path, submit, "", 204)
			task := history(voter, path, 1)[0]
			target, tag := path+"/"+task.ID, strconv.Quote(task.ETag)
			voter.call("PUT", target, map[string]string{"decision": "return", "note": "a\x00b"}, tag, 422)
			// A stage-bound task on an otherwise ordinary schema is never
			// actionable as an ordinary approval, but still blocks resubmission.
			const bind = "UPDATE af_data_record_approvals SET lifecycle_binding='{}' WHERE " + commentScope + " AND id=?"
			if _, err := db.ExecContext(t.Context(), managedSQL(bind, postgres), d.TenantID, d.ID, id, task.ID); err != nil {
				t.Fatalf("seed stage binding: %T", err)
			}
			for _, response := range []*httptest.ResponseRecorder{
				author.call("GET", path, nil, "", 422),
				voter.call("GET", path, nil, "", 422),
				voter.call("PUT", target, approve, tag, 422),
			} {
				if mutationDecode[c.Error](t, response).Code != "unsupported_lifecycle" {
					t.Fatal("stage task was silently treated as an ordinary approval")
				}
			}
			reader := actor(t, d.TenantID, outsider)
			history(reader, path, 0)
			reader.call("PUT", target, approve, tag, 404)
			author.call("POST", path, submit, "", 409)
		})
	}
}
