package data

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestCascadeBatchBoundaryAndConfirmation(t *testing.T) {
	h := handler{cfg: Config{CursorSecret: strings.Repeat("s", 32)}}
	p := c.Principal{TenantID: "a", Subject: "user"}
	root := c.CascadeDeleteNode{SchemaID: c.NewID(), ID: c.NewID()}
	plan := cascadePlan{Nodes: []c.CascadeDeleteNode{root}, Objects: []string{c.NewID()}, Scope: digest(root), Expires: time.Now().Add(time.Minute).Unix()}
	for count := 2; count <= 101; count++ {
		parent := plan.Nodes[count-2]
		plan.Nodes = append(plan.Nodes, c.CascadeDeleteNode{SchemaID: root.SchemaID, ID: c.NewID(), ParentSchemaID: root.SchemaID,
			ParentID: parent.ID, LinkID: c.NewID(), EdgeID: c.NewID(), Depth: count - 1})
		plan.Objects = append(plan.Objects, c.NewID())
		plan.Edges = append(plan.Edges, c.NewID())
		if count != 50 && count != 51 && count != 100 && count != 101 {
			continue
		}
		access := cascadeAccess{operations: make([]preparedTransactionOperation, count), links: make([]preparedTransactionLink, count-1)}
		for _, batch := range []bool{false, true} {
			plan.Batch = batch
			valid := count <= 100 && batch == (count > 50)
			token, err := h.signCascade(p, "session", plan)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = h.parseCascadeMode(p, "session", token, root, plan.Objects[0], !batch); err == nil {
				t.Fatal("confirmation crossed execution modes")
			}
			if _, err = h.parseCascadeMode(p, "session", token, root, plan.Objects[0], batch); (err == nil) != valid {
				t.Fatalf("unexpected confirmation validation for %d objects, batch=%t: %v", count, batch, err)
			}
			writes, err := access.cascadeWrites(batch)
			if (err == nil) != valid {
				t.Fatalf("unexpected write set for %d objects, batch=%t", count, batch)
			}
			if valid && batch && (len(writes.operations) != count-50 || len(writes.links) != count-50 ||
				&writes.operations[0] != &access.operations[50] || &writes.links[0] != &access.links[49]) {
				t.Fatal("batch must retain the complete prefix and remove each suffix node's incoming edge")
			}
		}
	}
}

func TestMySQLCascadeBatchRecoveryAndRollback(t *testing.T) {
	f := newCascadeFixture(t)
	ctx := t.Context()
	_, err := f.core.previewCascadeMode(ctx, f.p, f.session, f.root, f.etag, true)
	expectOwnerError(t, err, "cascade_batch_unneeded")
	body := c.WriteTransactionRequest{IdempotencyKey: c.NewID()}
	for i := range 49 {
		key := "part-" + strconv.Itoa(i)
		body.Operations = append(body.Operations, transactionCreate(f.second.Definition.ID, key, key))
		body.Links = append(body.Links, c.TransactionLinkCreate{LinkID: f.edge.LinkID, ClientKey: "edge-" + key,
			Source: c.TransactionEndpoint{ID: f.root.ID}, Target: c.TransactionEndpoint{ClientKey: key}})
	}
	started := time.Now()
	if out := f.transaction(body, false, 200); !out.Committed {
		t.Fatalf("fixture: %v", out.Error)
	}
	t.Logf("batch_create objects=49 links=49 elapsed_ms=%.3f", float64(time.Since(started))/float64(time.Millisecond))
	before := f.counts(t)
	_, err = f.core.previewCascade(ctx, f.p, f.session, f.root, f.etag)
	expectOwnerError(t, err, "cascade_budget")
	preview, err := f.core.previewCascadeMode(ctx, f.p, f.session, f.root, f.etag, true)
	if err != nil || preview.ObjectCount != 51 || preview.BatchObjectCount != 1 || preview.BatchLinkCount != 1 {
		t.Fatalf("unexpected batch preview: %v", err)
	}
	plan, err := f.core.parseCascadeMode(f.p, f.session, preview.Confirmation, f.root, f.etag, true)
	if err != nil {
		t.Fatal(err)
	}
	request := c.CascadeDeleteRequest{IdempotencyKey: c.NewID(), Confirmation: preview.Confirmation}
	// Revocation at the final check rolls back the suffix and its receipt.
	f.revoked = true
	_, err = f.core.executeCascade(ctx, f.p, f.session, request, plan, false)
	expectOwnerError(t, err, "unauthenticated")
	f.revoked = false
	status, err := f.core.executeCascade(ctx, f.p, f.session, request, plan, true)
	if err != nil || status.Status != "not_found" || before != f.counts(t) {
		t.Fatal("failed batch left a receipt, side effects or unowned parts")
	}
	// Race two submissions. Only the original key can replay this batch.
	type outcome struct {
		result c.CascadeDeleteResult
		err    error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			out, err := f.core.executeCascade(ctx, f.p, f.session, request, plan, false)
			results <- outcome{out, err}
		}()
	}
	replays := 0
	for range 2 {
		res := <-results
		if res.err != nil || !res.result.Committed || res.result.ObjectCount != 1 || res.result.LinkCount != 1 || res.result.RemainingObjectCount != 50 {
			t.Fatalf("batch failed: %v", res.err)
		}
		if res.result.Replayed {
			replays++
		}
	}
	after := f.counts(t)
	if replays != 1 || after != [7]int{1, 49, before[2] + 2, before[3] + 1, 49, 49, before[6] + 1} {
		t.Fatalf("expected exactly one batch, before=%v after=%v replays=%d", before, after, replays)
	}
	// Recover entirely from the retained tree and a fresh normal preview.
	finalRequest, remaining := f.preview(t)
	if len(remaining.Nodes) != 50 || digest(remaining.Nodes) != digest(plan.Nodes[:50]) {
		t.Fatal("retained tree is not the confirmed prefix")
	}
	f.revoked = true
	_, err = f.core.executeCascade(ctx, f.p, f.session, finalRequest, remaining, false)
	expectOwnerError(t, err, "unauthenticated")
	f.revoked = false
	if f.counts(t) != after {
		t.Fatal("interrupted final transaction affected the committed batch")
	}
	final, err := f.core.executeCascade(ctx, f.p, f.session, finalRequest, remaining, false)
	if err != nil || !final.Committed || final.ObjectCount != 50 || final.LinkCount != 49 || final.RemainingObjectCount != 0 {
		t.Fatalf("final transaction failed: %v", err)
	}
	status, err = f.core.executeCascade(ctx, f.p, f.session, request, plan, true)
	if err != nil || !status.Replayed || !status.Committed || status.RemainingObjectCount != 50 {
		t.Fatalf("earlier receipt was lost: %v", err)
	}
}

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
		return saveManagedLifecycleCompute(ctx, tx, f.session, run, false)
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
