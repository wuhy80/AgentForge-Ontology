package data

import (
	"bytes"
	"database/sql"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func ownerFixture(t *testing.T) (*transactionFixture, c.Definition) {
	t.Helper()
	f := newTransactionFixture(t)
	t.Cleanup(func() {
		for _, table := range []string{"af_data_composition_owners", "af_data_composition_locks"} {
			if _, err := f.engine.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", f.p.TenantID); err != nil {
				t.Error(err)
			}
		}
	})
	return f, c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindLink, Name: "强制归属",
		Link: &c.Link{Composition: true, RequiredOwner: true, SourceSchemaID: f.second.Definition.ID, TargetSchemaID: f.current.Definition.ID, Cardinality: "1:N", OnDelete: "restrict", ForwardName: "部件", ReverseName: "整体", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}}
}

func expectOwnerError(t *testing.T, err error, code string) {
	t.Helper()
	var api *apiError
	if !errors.As(err, &api) || api.code != code {
		t.Fatalf("expected %s, got %v", code, err)
	}
}

func TestMySQLRequiredOwnerWritePaths(t *testing.T) {
	f, d := ownerFixture(t)
	deleted := f.create("REMOVED")
	path := "/instances/" + deleted.ID
	f.call("DELETE", path, nil, deleted.ETag, 204)
	revision := mutationDecode[c.RecordHistoryPage](t, historyRequest(t, f.mutationFixture, "GET", path+"/history", nil, nil, 200)).Data[0].ID
	link := f.publishTestLink(t, d)
	before := f.transactionCounts()
	check := func(w *httptest.ResponseRecorder) {
		t.Helper()
		if failure := mutationDecode[c.Error](t, w); failure.Code != "composition_required" {
			t.Fatalf("wrong rejection: %s", failure.Code)
		}
	}
	check(f.call("POST", "/instances", c.WriteRequest{Values: mutationValues("ONE"), IdempotencyKey: c.NewID()}, "", 409))
	upsert := c.UpsertRequest{IdempotencyKey: c.NewID(), Match: c.WriteMatch{ID: c.NewID()}, Values: mutationValues("UPSERT")}
	check(f.call("POST", "/instances/upsert", upsert, "", 409))
	batch := c.BulkWriteRequest{IdempotencyKey: c.NewID(), Items: []c.BulkWriteItem{{ClientKey: "a", Values: mutationValues("BULK")}}}
	check(f.call("POST", "/instances/bulk-create", batch, "", 409))
	batch.IdempotencyKey = c.NewID()
	batch.Items[0].Match = &c.WriteMatch{ID: c.NewID()}
	check(f.call("POST", "/instances/bulk-upsert", batch, "", 409))
	recreate := c.RecordHistoryRestoreRequest{FieldIDs: []string{testFieldCode, testFieldDept, testFieldPrice}, IdempotencyKey: c.NewID()}
	check(historyRequest(t, f.mutationFixture, "POST", path+"/history/"+revision+"/restore", recreate, map[string]string{"If-None-Match": "*"}, 409))
	if before != f.transactionCounts() {
		t.Fatal("rejected part creation left data or events")
	}

	// The declaration is on the reverse direction of the fixture's models.
	mixed := mixedLinkRequest(f, link)
	mixed.Links[0].Source, mixed.Links[0].Target = mixed.Links[0].Target, mixed.Links[0].Source
	result := f.transaction(mixed, false, 200)
	if !result.Committed {
		t.Fatalf("valid assembly failed: %+v", result.Error)
	}
	part := result.Results[0]
	upsert.Match.ID = part.ID
	updated := mutationDecode[c.WriteResult](t, f.call("POST", "/instances/upsert", upsert, part.ETag, 200))
	if updated.Outcome != "updated" {
		t.Fatal("existing part cannot be updated")
	}
	edge := result.LinkResults[0].Instance
	detach := c.TransactionLinkDelete{LinkID: d.ID, ClientKey: "detach", ID: edge.ID, IfMatch: `"` + edge.ETag + `"`}
	remove := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), LinkDeletes: []c.TransactionLinkDelete{detach}, Operations: []c.TransactionOperation{
		{Operation: "delete", ClientKey: "part", SchemaID: d.Link.TargetSchemaID, ID: part.ID, IfMatch: `"` + updated.ETag + `"`},
	}}
	if out := f.transaction(remove, false, 200); !out.Committed || !f.transaction(remove, false, 200).Replayed {
		t.Fatalf("delete part and detach: %+v", out.Error)
	}
}

func TestMySQLRequiredOwnerPrepareBlocksOrphans(t *testing.T) {
	f, d := ownerFixture(t)
	ctx := t.Context()
	req := c.PrepareRequest{Definition: d, Digest: digest(d), OperationID: c.NewID()}
	if _, err := f.core.previewLink(ctx, req); err != nil {
		t.Fatal(err)
	}
	// Hold a writer in the Schema gate while the publication is submitted.
	tx, err := f.engine.DB().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = f.core.checkGate(ctx, tx, f.p, f.current, true); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := f.core.prepareLink(ctx, req); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("prepare passed an admitted writer: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	store := &platformMutationStore{h: f.core, tx: tx, p: f.p, current: f.current}
	part := c.Instance{SchemaID: d.Link.TargetSchemaID, ID: c.NewID(), ETag: c.NewID(), Values: mutationValues("ADMITTED")}
	part.Values[testFieldPrice] = raw(nil)
	if err = store.Insert(ctx, part); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expectOwnerError(t, <-done, "composition_orphans")
	_, err = f.core.previewLink(ctx, req)
	expectOwnerError(t, err, "composition_orphans")
	f.call("DELETE", "/instances/"+part.ID, nil, part.ETag, 204)
	t.Cleanup(func() { _, _ = f.engine.DB().Exec("DROP TABLE IF EXISTS " + quote(linkTableName(d.ID))) })
	if _, err = f.core.prepareLink(ctx, req); err != nil {
		t.Fatal(err)
	}
	// Simulate interruption after the durable gate was closed, before activation.
	if _, err = f.engine.DB().Exec("UPDATE af_data_gates SET status='preparing' WHERE tenant_id=? AND definition_id=?", d.TenantID, d.ID); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"preparing", "prepared"} {
		w := f.call("POST", "/instances", c.WriteRequest{Values: mutationValues(phase), IdempotencyKey: c.NewID()}, "", 409)
		if mutationDecode[c.Error](t, w).Code != "composition_required" {
			t.Fatal("pre-activation gap")
		}
		if _, err = f.core.prepareLink(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if err = f.engine.WithTx(ctx, func(tx *sql.Tx) error {
		required, err := requiresOwner(ctx, tx, "other-tenant", d.Link.TargetSchemaID)
		if required {
			t.Fatal("cross-tenant composition requirement")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMySQLRequiredOwnerRootAndDrift(t *testing.T) {
	f, d := ownerFixture(t)
	ctx := t.Context()
	model := d.Link.TargetSchemaID
	d.Link.SourceSchemaID = model
	_, err := f.core.previewLink(ctx, c.PrepareRequest{Definition: d})
	expectOwnerError(t, err, "composition_without_root")
	other := d
	l := *d.Link
	other.Link = &l
	other.ID = c.NewID()
	other.Link.SourceSchemaID = f.second.Definition.ID
	other.Link.RequiredOwner = false
	root := f.publishTestLink(t, other)
	f.publishTestLink(t, d)
	// The last path from an unconstrained root cannot be disabled.
	if err = f.engine.WithTx(ctx, func(tx *sql.Tx) error { return validateOwnerChange(ctx, tx, root.Definition, true, false) }); err == nil {
		t.Fatal("sole root removal allowed")
	}
	expectOwnerError(t, err, "composition_without_root")
	mixed := mixedLinkRequest(f, root)
	mixed.Links[0].Source, mixed.Links[0].Target = mixed.Links[0].Target, mixed.Links[0].Source
	result := f.transaction(mixed, false, 200)
	if !result.Committed {
		t.Fatalf("optional path should satisfy owner: %+v", result.Error)
	}
	if _, err = f.engine.DB().Exec("UPDATE af_data_composition_owners SET edge_id=? WHERE tenant_id=? AND part_id=?", c.NewID(), d.TenantID, result.Results[0].ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.core.previewLink(ctx, c.PrepareRequest{Definition: d})
	expectOwnerError(t, err, "composition_drift")
}

func TestMySQLRequiredOwnerConcurrentTransfers(t *testing.T) {
	f, d := ownerFixture(t)
	d.Link.SourceSchemaID, d.Link.TargetSchemaID = d.Link.TargetSchemaID, d.Link.SourceSchemaID
	first := f.publishTestLink(t, d)
	alt := d
	alt.ID = c.NewID()
	alt.Link = &c.Link{}
	*alt.Link = *d.Link
	alt.Link.RequiredOwner = false
	second := f.publishTestLink(t, alt)
	original := f.transaction(mixedLinkRequest(f, first), false, 200)
	if !original.Committed {
		t.Fatal(original.Error)
	}
	part := original.Results[1].ID
	start, results := make(chan struct{}), make(chan *httptest.ResponseRecorder, 2)
	for _, code := range []string{"LEFT", "RIGHT"} {
		request := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), LinkDeletes: []c.TransactionLinkDelete{deleteTransactionEdge(original.LinkResults[0])},
			Operations: []c.TransactionOperation{transactionCreate(f.current.Definition.ID, "whole", code)},
			Links:      []c.TransactionLinkCreate{{ClientKey: "edge", LinkID: second.Definition.ID, Source: c.TransactionEndpoint{ClientKey: "whole"}, Target: c.TransactionEndpoint{ID: part}}}}
		r := httptest.NewRequest("POST", "/data/transactions", bytes.NewReader(mustMutationJSON(t, request)))
		r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
		go func() { <-start; w := httptest.NewRecorder(); f.handler.ServeHTTP(w, r); results <- w }()
	}
	close(start)
	var winner, loser c.WriteTransactionResult
	for range 2 {
		select {
		case w := <-results:
			if w.Code != 200 {
				t.Fatalf("transfer HTTP %d", w.Code)
			}
			r := mutationDecode[c.WriteTransactionResult](t, w)
			if r.Committed {
				winner = r
			} else {
				loser = r
			}
		case <-time.After(8 * time.Second):
			t.Fatal("transfer timed out")
		}
	}
	if len(winner.LinkResults) != 1 || loser.Status != "failed" || loser.Error == nil {
		t.Fatal("expected exactly one successful transfer")
	}
	var owner, edge string
	if err := f.engine.DB().QueryRow("SELECT whole_id,edge_id FROM af_data_composition_owners WHERE tenant_id=? AND part_schema=? AND part_id=?", f.p.TenantID, d.Link.TargetSchemaID, part).Scan(&owner, &edge); err != nil {
		t.Fatal(err)
	}
	if owner != winner.Results[0].ID || edge != winner.LinkResults[0].Instance.ID || f.transactionCounts()[0] != 2 {
		t.Fatal("loser leaked state or winner lost its claim")
	}
	for _, link := range []c.CurrentDefinition{first, second} {
		if err := verifyComposition(t.Context(), f.engine.DB(), link.Definition, false); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMySQLRequiredOwnerBeforeMigration(t *testing.T) {
	f, d := ownerFixture(t)
	ctx := t.Context()
	// Shadow the gate table on this one connection to model pre-048 storage.
	err := f.engine.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TEMPORARY TABLE af_data_gates (tenant_id varbinary(128), definition_id varchar(64), definition longtext,status varchar(20))`); err != nil {
			return err
		}
		defer tx.ExecContext(ctx, "DROP TEMPORARY TABLE af_data_gates")
		if err := preventOrphan(ctx, tx, d.TenantID, d.Link.TargetSchemaID); err != nil {
			return err
		}
		expectOwnerError(t, validateOwnerChange(ctx, tx, d, false, true), "composition_unavailable")
		if _, err := tx.ExecContext(ctx, "INSERT INTO af_data_gates VALUES (?,?,?,'ready')", d.TenantID, d.ID, mustMutationJSON(t, d)); err != nil {
			return err
		}
		expectOwnerError(t, preventOrphan(ctx, tx, d.TenantID, d.Link.TargetSchemaID), "composition_required")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
