package data

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestCascadeConfirmationIsBoundToCurrentIntent(t *testing.T) {
	h := handler{cfg: Config{CursorSecret: strings.Repeat("k", 32)}}
	p := c.Principal{TenantID: "a", Subject: "user"}
	root := c.CascadeDeleteNode{SchemaID: c.NewID(), ID: c.NewID()}
	plan := cascadePlan{Nodes: []c.CascadeDeleteNode{root, {SchemaID: root.SchemaID, ID: c.NewID(), Depth: 1}}, Objects: []string{c.NewID(), c.NewID()}, Edges: []string{c.NewID()}, Scope: "scope", Expires: time.Now().Add(time.Minute).Unix()}
	token, err := h.signCascade(p, "session", plan)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := h.parseCascade(p, "session", token, root, plan.Objects[0]); err != nil || digest(got) != digest(plan) {
		t.Fatal("valid plan rejected")
	}
	for _, tc := range []struct {
		principal             c.Principal
		session, confirmation string
		root                  c.CascadeDeleteNode
		etag                  string
	}{
		{c.Principal{TenantID: "b", Subject: p.Subject}, "session", token, root, plan.Objects[0]},
		{c.Principal{TenantID: p.TenantID, Subject: "other"}, "session", token, root, plan.Objects[0]},
		{p, "other", token, root, plan.Objects[0]},
		{p, "session", token + "!", root, plan.Objects[0]},
		{p, "session", token, plan.Nodes[1], plan.Objects[0]},
		{p, "session", token, root, plan.Objects[1]},
	} {
		if _, err := h.parseCascade(tc.principal, tc.session, tc.confirmation, tc.root, tc.etag); err == nil {
			t.Fatal("accepted altered confirmation scope")
		}
	}
}

type cascadeFixture struct {
	*transactionFixture
	root    c.CascadeDeleteNode
	etag    string
	edge    c.LinkInstance
	session string
	revoked bool
}

func newCascadeFixture(t *testing.T) *cascadeFixture {
	t.Helper()
	f, d := ownerFixture(t)
	d.Link.SourceSchemaID, d.Link.TargetSchemaID = d.Link.TargetSchemaID, d.Link.SourceSchemaID
	d.Link.CascadeDeleteParts = true
	link := f.publishTestLink(t, d)
	result := f.transaction(mixedLinkRequest(f, link), false, 200)
	if !result.Committed {
		t.Fatal(result.Error)
	}
	root := result.Results[0]
	fixture := &cascadeFixture{transactionFixture: f, root: c.CascadeDeleteNode{SchemaID: root.SchemaID, ID: root.ID}, etag: root.ETag, edge: result.LinkResults[0].Instance, session: "fixture-session"}
	f.core.cfg.SessionChecker = transactionSessionFunc(func(ctx context.Context, check c.SessionCheck) (c.Session, error) {
		if fixture.revoked || check.SessionFingerprint != fixture.session {
			return c.Session{}, errors.New("revoked")
		}
		return c.Session{User: c.User{ID: f.p.Subject, TenantID: f.p.TenantID, Enabled: true}, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	return fixture
}

func (f *cascadeFixture) preview(t *testing.T) (c.CascadeDeleteRequest, cascadePlan) {
	t.Helper()
	out, err := f.core.previewCascade(t.Context(), f.p, f.session, f.root, f.etag)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := f.core.parseCascade(f.p, f.session, out.Confirmation, f.root, f.etag)
	if err != nil {
		t.Fatal(err)
	}
	return c.CascadeDeleteRequest{IdempotencyKey: c.NewID(), Confirmation: out.Confirmation}, plan
}

func (f *cascadeFixture) counts(t *testing.T) [7]int {
	t.Helper()
	counts := transactionLinkCounts(t, f.transactionFixture, f.edge.LinkID)
	var owners, history int
	for table, out := range map[string]*int{"af_data_composition_owners": &owners, "af_data_record_history": &history} {
		if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM "+table+" WHERE tenant_id=?", f.p.TenantID).Scan(out); err != nil {
			t.Fatal(err)
		}
	}
	return [7]int{counts[0], counts[1], counts[2], counts[3], counts[4], owners, history}
}

func TestMySQLCascadeRollbackOnFinalSessionCheck(t *testing.T) {
	f := newCascadeFixture(t)
	before := f.counts(t)
	req, plan := f.preview(t)
	if f.counts(t) != before {
		t.Fatal("preview changed business state")
	}
	f.revoked = true
	_, err := f.core.executeCascade(t.Context(), f.p, f.session, req, plan, false)
	expectOwnerError(t, err, "unauthenticated")
	if f.counts(t) != before {
		t.Fatal("revocation leaked writes, history, events, receipt or claims")
	}
	f.revoked = false
	status, err := f.core.executeCascade(t.Context(), f.p, f.session, req, plan, true)
	if err != nil || status.Status != "not_found" {
		t.Fatal("rollback left terminal receipt")
	}
}

func TestMySQLCascadeCompetingConfirmations(t *testing.T) {
	f := newCascadeFixture(t)
	before := f.counts(t)
	req, plan := f.preview(t)
	start := make(chan struct{})
	type outcome struct {
		result c.CascadeDeleteResult
		err    error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-start
			result, err := f.core.executeCascade(t.Context(), f.p, f.session, req, plan, false)
			results <- outcome{result, err}
		}()
	}
	close(start)
	replayed := 0
	for range 2 {
		select {
		case out := <-results:
			if out.err != nil || !out.result.Committed || out.result.ObjectCount != 2 || out.result.LinkCount != 1 {
				t.Fatalf("competing deletion: %v", out.err)
			}
			if out.result.Replayed {
				replayed++
			}
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent cascade timed out")
		}
	}
	if replayed != 1 || f.counts(t) != [7]int{0, 0, before[2] + 3, before[3] + 1, 0, 0, before[6] + 2} {
		t.Fatal("cascade did not commit exactly once")
	}
	// Reusing the original intent must only deliver a receipt, even when the
	// confirmation deadline has since passed. No fresh claim can be made.
	plan.Expires = time.Now().Add(-time.Minute).Unix()
	late, err := f.core.executeCascade(t.Context(), f.p, f.session, req, plan, true)
	if err != nil || !late.Committed || !late.Replayed {
		t.Fatal("expired status recovery failed")
	}
	req.IdempotencyKey = c.NewID()
	_, err = f.core.executeCascade(t.Context(), f.p, f.session, req, plan, false)
	expectOwnerError(t, err, "cascade_expired")
}

func TestMySQLCascadeDriftAndPendingCalculation(t *testing.T) {
	f := newCascadeFixture(t)
	ctx := t.Context()
	db := f.engine.DB()
	req, plan := f.preview(t)
	edgeTable := quote(linkTableName(f.edge.LinkID))
	if _, err := db.Exec("UPDATE "+edgeTable+" SET etag=? WHERE tenant_id=? AND id=?", c.NewID(), f.p.TenantID, f.edge.ID); err != nil {
		t.Fatal(err)
	}
	before := f.counts(t)
	_, err := f.core.executeCascade(ctx, f.p, f.session, req, plan, false)
	expectOwnerError(t, err, "cascade_changed")
	if f.counts(t) != before {
		t.Fatal("changed edge was deleted")
	}
	req, plan = f.preview(t)
	if _, err = db.Exec("UPDATE "+quote(tableName(f.second.Definition.ID))+" SET etag=? WHERE tenant_id=? AND id=?", c.NewID(), f.p.TenantID, f.edge.TargetID); err != nil {
		t.Fatal(err)
	}
	_, err = f.core.executeCascade(ctx, f.p, f.session, req, plan, false)
	expectOwnerError(t, err, "cascade_changed")
	req, plan = f.preview(t)
	run := c.NewID()
	if err = f.engine.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload) VALUES (?,?,?,?,'record.lifecycle.transitioned','{}')", run, f.p.TenantID, f.second.Definition.ID, f.edge.TargetID); err != nil {
			return err
		}
		return saveLifecycleCompute(ctx, tx, f.session, run)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec("DELETE FROM af_data_lifecycle_computations WHERE id=?", run) })
	before = f.counts(t)
	_, err = f.core.executeCascade(ctx, f.p, f.session, req, plan, false)
	expectOwnerError(t, err, "cascade_blocked")
	_, err = f.core.previewCascade(ctx, f.p, f.session, f.root, f.etag)
	expectOwnerError(t, err, "cascade_blocked")
	if f.counts(t) != before {
		t.Fatal("pending computation was orphaned")
	}
}
