package data

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLManagedCascade(t *testing.T) {
	testManagedCascade(t, "mysql")
}

func TestPostgreSQLManagedCascade(t *testing.T) {
	testManagedCascade(t, "postgresql")
}

func TestPostgreSQLManagedCascadeSavepoint(t *testing.T) {
	f := newManagedCascadeTest(t, "postgresql")
	request, _ := f.preview("", 2)
	// Force a real 23505 on the first history insertion after the ownership
	// and Link deletions. The temporary index covers this synthetic tenant only.
	db := f.engine.DB()
	name := pgManagedIdent("cascade_history_" + digest(c.NewID())[:16])
	if !uuidPattern.MatchString(f.left.TenantID) {
		t.Fatal("expected a synthetic tenant")
	}
	create := "CREATE UNIQUE INDEX " + name + " ON public.af_data_record_history (tenant_id,schema_id,entity_id) WHERE tenant_id='" + f.left.TenantID + "'"
	if _, err := db.ExecContext(t.Context(), create); err != nil {
		t.Fatalf("create history conflict fixture: %T", err)
	}
	drop := "DROP INDEX IF EXISTS public." + name
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, drop); err != nil {
			t.Error("could not remove test index")
		}
	})
	var failed c.CascadeDeleteResult
	f.post("", request, 200, &failed)
	if failed.Committed || failed.Replayed || failed.Status != "failed" || failed.Error == nil || failed.Error.Code != "constraint_conflict" ||
		failed.LinkCount != 0 || failed.ObjectCount != 0 || failed.RemainingObjectCount != 0 {
		t.Fatal("expected a minimal durable constraint failure")
	}
	f.counts(1, 1, 2, 3, 2)
	if _, err := db.ExecContext(t.Context(), drop); err != nil {
		t.Fatal("could not clear test conflict")
	}
	failed.Replayed = true
	f.result("/status", request, failed)
	f.result("", request, failed)
	f.counts(1, 1, 2, 3, 2)
	fresh, _ := f.preview("", 2)
	f.commit("", fresh, 2, 1, 0)
	f.counts(0, 0, 4, 6, 3)
}

type managedCascadeTest struct {
	*managedRelationFixture
	t           *testing.T
	browser     http.Handler
	token, csrf string
	root, part  c.WriteResult
	claim       c.LinkInstance
	revoked     bool
}

func newManagedCascadeFixture(t *testing.T, driver string) *managedRelationFixture {
	t.Helper()
	f := newManagedTransactionFixture(t, driver, func(link *c.Link) {
		link.Cardinality, link.Composition, link.RequiredOwner, link.CascadeDeleteParts = "1:N", true, true, true
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_composition_owners", "af_data_composition_locks"} {
			stmt := managedSQL("DELETE FROM "+table+" WHERE tenant_id=?", driver == "postgresql")
			if _, err := f.engine.DB().ExecContext(ctx, stmt, f.left.TenantID); err != nil {
				t.Errorf("clean up cascade fixture %s: %T", table, err)
			}
		}
	})
	return f
}

func newManagedCascadeTest(t *testing.T, driver string) *managedCascadeTest {
	t.Helper()
	f := newManagedCascadeFixture(t, driver)
	return managedCascadeBrowser(t, f, commitMixedTransaction(t, f, mixedTransactionBody(f)))
}

func managedCascadeBrowser(t *testing.T, f *managedRelationFixture, created c.WriteTransactionResult, extra ...c.Definition) *managedCascadeTest {
	t.Helper()
	b := &managedCascadeTest{
		managedRelationFixture: f, t: t, token: digest(c.NewID()), csrf: digest(c.NewID()),
		root: created.Results[0], part: created.Results[1], claim: created.LinkResults[0].Instance,
	}
	h, p := managedReceiptWorker(t, f, extra...)
	h.cfg.CursorSecret, h.cfg.ServiceToken = c.NewID(), c.NewID()
	allow := h.cfg.Authorizer
	h.cfg.Authorizer = authorizerFunc(func(ctx context.Context, caller c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		f.mu.RLock()
		grant, ok := f.grants[[2]string{req.Operation, req.ResourceID}]
		f.mu.RUnlock()
		if ok {
			return grant, nil
		}
		return allow.Authorize(ctx, caller, req)
	})
	// Admit the browser POST even in the rollback case. Only the final
	// fingerprint check inside the cascade transaction sees revocation.
	h.cfg.SessionChecker = transactionSessionFunc(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		switch check.Method {
		case http.MethodPost:
			if check.Token != b.token {
				return c.Session{}, errors.New("unknown browser session")
			}
		case http.MethodGet:
			if b.revoked || check.SessionFingerprint != sessionFingerprint(b.token) {
				return c.Session{}, errors.New("invalid or revoked session")
			}
		default:
			return c.Session{}, errors.New("unexpected session check")
		}
		return c.Session{User: c.User{ID: p.Subject, TenantID: p.TenantID, Enabled: true},
			CSRFToken: b.csrf, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	b.browser = platform.ProtectSessionRoutes(h.cfg.ServiceToken, false, h.cfg.SessionChecker, NewHandler(h.cfg))
	return b
}

func (f *managedCascadeTest) post(suffix string, body any, status int, out any) {
	f.t.Helper()
	const origin = "http://workbench.test"
	path := "/data/schemas/" + f.root.SchemaID + "/instances/" + f.root.ID + "/cascade-delete" + suffix
	req := httptest.NewRequestWithContext(f.t.Context(), "POST", origin+path, bytes.NewReader(mustMutationJSON(f.t, body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	req.Header.Set("X-CSRF-Token", f.csrf)
	req.Header.Set("If-Match", strconv.Quote(f.root.ETag))
	req.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: f.token})
	w := httptest.NewRecorder()
	f.browser.ServeHTTP(w, req)
	if w.Code != status {
		var failure c.Error
		_ = json.Unmarshal(w.Body.Bytes(), &failure)
		f.t.Fatalf("cascade-delete%s returned HTTP %d (%s), want %d", suffix, w.Code, failure.Code, status)
	}
	if w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), out) != nil {
		f.t.Fatal("invalid or cacheable cascade response")
	}
}

func (f *managedCascadeTest) reject(suffix string, body any, status int, code string) {
	f.t.Helper()
	var failure c.Error
	f.post(suffix, body, status, &failure)
	if failure.Code != code {
		f.t.Fatalf("cascade-delete%s got %q, want %q", suffix, failure.Code, code)
	}
}

func (f *managedCascadeTest) preview(mode string, count int) (c.CascadeDeleteRequest, []c.CascadeDeleteNode) {
	f.t.Helper()
	var got c.CascadeDeletePreview
	f.post(mode+"/preview", struct{}{}, 200, &got)
	root := c.CascadeDeleteNode{SchemaID: f.root.SchemaID, ID: f.root.ID}
	batch := max(0, count-c.MaxCascadeAtomicObjects)
	expires, err := time.Parse(time.RFC3339, got.ExpiresAt)
	if err != nil || !expires.After(time.Now()) || got.Confirmation == "" || got.ObjectCount != count || got.LinkCount != count-1 ||
		got.BatchObjectCount != batch || got.BatchLinkCount != batch || got.MaxDepth != 1 || len(got.Objects) != count || got.Objects[0] != root {
		f.t.Fatal("unexpected cascade preview scope, expiry or batch counts")
	}
	for i, child := range got.Objects[1:] {
		if child.Depth != 1 || child.ParentSchemaID != root.SchemaID || child.ParentID != root.ID ||
			child.SchemaID != f.right.ID || child.LinkID != f.edge.ID || !uuidPattern.MatchString(child.EdgeID) ||
			!uuidPattern.MatchString(child.ID) || i > 0 && child.ID <= got.Objects[i].ID {
			f.t.Fatalf("unexpected cascade member at position %d", i+1)
		}
	}
	if count == 2 && (got.Objects[1].ID != f.part.ID || got.Objects[1].EdgeID != f.claim.ID) {
		f.t.Fatal("preview did not identify the registered part and edge")
	}
	return c.CascadeDeleteRequest{IdempotencyKey: c.NewID(), Confirmation: got.Confirmation}, got.Objects
}

func (f *managedCascadeTest) result(suffix string, req c.CascadeDeleteRequest, want c.CascadeDeleteResult) {
	f.t.Helper()
	var got c.CascadeDeleteResult
	f.post(suffix, req, 200, &got)
	if !reflect.DeepEqual(got, want) {
		f.t.Fatalf("unexpected cascade-delete%s receipt, status %q, objects %d, links %d, remaining %d, replayed %t",
			suffix, got.Status, got.ObjectCount, got.LinkCount, got.RemainingObjectCount, got.Replayed)
	}
}

func (f *managedCascadeTest) commit(mode string, req c.CascadeDeleteRequest, objects, links, remaining int) {
	f.t.Helper()
	want := c.CascadeDeleteResult{Status: "committed", Committed: true, ObjectCount: objects, LinkCount: links, RemainingObjectCount: remaining}
	f.result(mode, req, want)
	want.Replayed = true
	f.result(mode+"/status", req, want)
	f.result(mode, req, want)
}

func (f *managedCascadeTest) counts(roots, parts, history, events, receipts int) {
	f.t.Helper()
	f.txCounts(f.t, roots, parts, parts, history, events, receipts)
	// Every retained part has exactly one incoming composition edge. Compare
	// the physical edges and registry identities as well as their counts.
	postgres := f.engine.Capabilities().Driver == "postgresql"
	var owners int
	stmt := managedSQL("SELECT COUNT(*) FROM af_data_composition_owners WHERE tenant_id=?", postgres)
	if err := f.engine.DB().QueryRowContext(f.t.Context(), stmt, f.left.TenantID).Scan(&owners); err != nil || owners != parts {
		f.t.Fatalf("cascade owner count got %d want %d (%T)", owners, parts, err)
	}
	if err := verifyPlatformComposition(f.t.Context(), f.engine.DB(), f.edge, false, postgres); err != nil {
		f.t.Fatalf("cascade left inconsistent owner registrations (%T)", err)
	}
}

func testManagedCascade(t *testing.T, driver string) {
	missing := c.CascadeDeleteResult{Status: "not_found"}
	t.Run("PreviewConfirmReplay", func(t *testing.T) {
		f := newManagedCascadeTest(t, driver)
		req, _ := f.preview("", 2)
		f.result("/status", req, missing)
		invalid := req
		invalid.Confirmation += "!"
		f.reject("", invalid, 422, "invalid_cascade_confirmation")
		f.reject("/batch", req, 422, "invalid_cascade_confirmation")
		original := f.token
		f.token = digest(c.NewID())
		f.reject("", req, 422, "invalid_cascade_confirmation")
		f.token = original
		f.counts(1, 1, 2, 3, 1)
		f.commit("", req, 2, 1, 0)
		f.counts(0, 0, 4, 6, 2)
		if f.events(t, "link.deleted") != 1 {
			t.Fatal("expected exactly one committed Link deletion")
		}
	})

	t.Run("Authorization", func(t *testing.T) {
		f := newManagedCascadeTest(t, driver)
		allow := c.Decision{Allow: true, State: "initial", ReadFields: []string{"*"}, WriteFields: []string{"*"}}
		parts := func(dept string) {
			filtered := allow
			filtered.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(dept)}
			f.set(t, "instance.query", f.right.ID, filtered)
		}
		parts("D2")
		f.reject("/preview", struct{}{}, 403, "forbidden_row")
		parts("D1")
		req, _ := f.preview("", 2)
		f.set(t, "instance.delete", f.right.ID, c.Decision{})
		f.reject("", req, 403, "forbidden")
		f.set(t, "instance.delete", f.right.ID, allow)
		f.set(t, "link.delete", f.edge.ID, c.Decision{})
		f.reject("", req, 403, "forbidden")
		f.set(t, "link.delete", f.edge.ID, allow)
		parts("D2")
		f.reject("", req, 409, "cascade_changed")
		f.counts(1, 1, 2, 3, 1)
		parts("D1")
		f.commit("", req, 2, 1, 0)
		f.set(t, "link.query", f.edge.ID, c.Decision{})
		f.reject("/status", req, 403, "forbidden")
		f.counts(0, 0, 4, 6, 2)
	})

	t.Run("ETagChanges", func(t *testing.T) {
		f := newManagedCascadeTest(t, driver)
		for _, tc := range []struct {
			table, id, code string
			status          int
		}{
			{linkTableName(f.edge.ID), f.claim.ID, "cascade_changed", 409},
			{tableName(f.right.ID), f.part.ID, "cascade_changed", 409},
			{tableName(f.left.ID), f.root.ID, "precondition_failed", 412},
		} {
			req, _ := f.preview("", 2)
			stmt := managedSQL("UPDATE "+quote(tc.table)+" SET etag=? WHERE tenant_id=? AND id=?", driver == "postgresql")
			changed, err := f.engine.DB().ExecContext(t.Context(), stmt, c.NewID(), f.left.TenantID, tc.id)
			if err != nil {
				t.Fatalf("change fixture ETag: %T", err)
			}
			if n, err := changed.RowsAffected(); err != nil || n != 1 {
				t.Fatal("expected one changed fixture ETag")
			}
			f.reject("", req, tc.status, tc.code)
			f.result("/status", req, missing)
			f.counts(1, 1, 2, 3, 1)
		}
	})

	t.Run("SessionRollback", func(t *testing.T) {
		f := newManagedCascadeTest(t, driver)
		req, _ := f.preview("", 2)
		f.revoked = true
		f.reject("", req, 403, "unauthenticated")
		f.revoked = false
		f.result("/status", req, missing)
		f.counts(1, 1, 2, 3, 1)
		checkTransactionObject(t, f.managedRelationFixture, f.root)
		checkTransactionObject(t, f.managedRelationFixture, f.part)
		f.commit("", req, 2, 1, 0)
		f.counts(0, 0, 4, 6, 2)
	})

	t.Run("AdditionalReferences", func(t *testing.T) {
		f := newManagedCascadeTest(t, driver)
		// The extra table is deliberately absent from the caller's metadata.
		// Its physical FK to a part must still block the whole deletion.
		def, link := f.edge, *f.edge.Link
		link.Composition, link.RequiredOwner, link.CascadeDeleteParts = false, false, false
		def.ID, def.Name, def.Link = c.NewID(), "其他引用", &link
		f.createLink(t, def)
		other := managedRelationFixture{managedReadFixture: f.managedReadFixture, left: f.left, right: f.right, edge: def}
		source := c.NewID()
		f.add(t, f.left, source, "extra", "D1", nil)
		req, _ := f.preview("", 2)
		other.connect(t, c.LinkInstance{SourceID: source, TargetID: f.part.ID})
		f.reject("", req, 409, "cascade_blocked")
		f.reject("/preview", struct{}{}, 409, "cascade_blocked")
		f.result("/status", req, missing)
		f.counts(2, 1, 2, 3, 1)
		other.txCounts(t, 2, 1, 1, 2, 3, 1)
	})

	t.Run("CorruptReceipt", func(t *testing.T) {
		f := newManagedCascadeTest(t, driver)
		req, _ := f.preview("", 2)
		f.commit("", req, 2, 1, 0)
		bind := func(s string) string { return managedSQL(s, driver == "postgresql") }
		const where = " WHERE tenant_id=? AND subject_id=? AND request_key=?"
		key := "cascade:" + digest(req.IdempotencyKey)
		var raw string
		var saved transactionSaved
		db := f.engine.DB()
		if err := db.QueryRowContext(t.Context(), bind("SELECT response FROM af_data_transaction_receipts"+where), f.left.TenantID, "read-test", key).Scan(&raw); err != nil || json.Unmarshal([]byte(raw), &saved) != nil || len(saved.LinkDeletes) != 1 {
			t.Fatal("missing original cascade receipt")
		}
		saved.Links = saved.LinkDeletes
		if _, err := db.ExecContext(t.Context(), bind("UPDATE af_data_transaction_receipts SET response=?"+where), string(mustMutationJSON(t, saved)), f.left.TenantID, "read-test", key); err != nil {
			t.Fatal("could not stage an inconsistent cascade receipt")
		}
		f.reject("/status", req, 500, "idempotency_corrupt")
		f.reject("", req, 500, "idempotency_corrupt")
		f.counts(0, 0, 4, 6, 2)
	})

	t.Run("BatchRecovery", func(t *testing.T) {
		f := newManagedCascadeTest(t, driver)
		f.reject("/batch/preview", struct{}{}, 409, "cascade_batch_unneeded")
		add := c.WriteTransactionRequest{IdempotencyKey: c.NewID()}
		for i := range 49 {
			key := "part-" + strconv.Itoa(i)
			add.Operations = append(add.Operations, transactionCreate(f.right.ID, key, key))
			add.Links = append(add.Links, c.TransactionLinkCreate{
				LinkID: f.edge.ID, ClientKey: "edge-" + key,
				Source: c.TransactionEndpoint{ID: f.root.ID}, Target: c.TransactionEndpoint{ClientKey: key},
			})
		}
		started := time.Now()
		commitMixedTransaction(t, f.managedRelationFixture, add)
		t.Logf("batch_create objects=49 links=49 elapsed_ms=%.3f", float64(time.Since(started))/float64(time.Millisecond))
		f.reject("/preview", struct{}{}, 422, "cascade_budget")
		req, all := f.preview("/batch", 51)
		f.reject("", req, 422, "invalid_cascade_confirmation")
		f.revoked = true
		f.reject("/batch", req, 403, "unauthenticated")
		f.revoked = false
		f.result("/batch/status", req, missing)
		f.counts(1, 50, 51, 101, 2)
		f.commit("/batch", req, 1, 1, 50)
		f.counts(1, 49, 52, 103, 3)
		final, retained := f.preview("", 50)
		if !slices.Equal(retained, all[:50]) {
			t.Fatal("batch did not retain the confirmed prefix")
		}
		// The final deletion is a separate intent. A failed attempt must
		// leave the earlier batch committed and the retained prefix intact.
		reused := final
		reused.IdempotencyKey = req.IdempotencyKey
		f.reject("", reused, 409, "idempotency_conflict")
		f.revoked = true
		f.reject("", final, 403, "unauthenticated")
		f.revoked = false
		f.result("/status", final, missing)
		f.counts(1, 49, 52, 103, 3)
		f.commit("", final, 50, 49, 0)
		f.result("/batch/status", req, c.CascadeDeleteResult{
			Status: "committed", Committed: true, Replayed: true, ObjectCount: 1, LinkCount: 1, RemainingObjectCount: 50,
		})
		f.counts(0, 0, 102, 202, 4)
	})
}
