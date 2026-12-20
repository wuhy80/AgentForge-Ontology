package data

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestTransactionContextRefCapability(t *testing.T) {
	r := httptest.NewRequest("GET", "/data/capabilities", nil)
	r = r.WithContext(platform.WithPrincipal(r.Context(), c.Principal{TenantID: "tenant", Subject: "context-user"}))
	w := httptest.NewRecorder()
	NewHandler(Config{}).ServeHTTP(w, r)
	var capabilities struct {
		Enabled bool `json:"transactionLinkContextRefs"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &capabilities) != nil || !capabilities.Enabled {
		t.Fatal("missing transactionLinkContextRefs capability")
	}
}

func newContextRefTransaction(t *testing.T, topology string) (*transactionFixture, c.WriteTransactionRequest) {
	t.Helper()
	f := newTransactionFixture(t)
	nodes, contexts := f.current.Definition.ID, f.second.Definition.ID
	cardinality := "1:N"
	if topology == "dag" {
		cardinality = "N:M"
	}
	link := f.publishTestLink(t, c.Definition{
		ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindLink, Name: "上下文拓扑",
		Link: &c.Link{
			SourceSchemaID: nodes, TargetSchemaID: nodes, ContextSchemaID: contexts,
			ForwardName: "子节点", ReverseName: "父节点", Topology: topology, Cardinality: cardinality,
			OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
		},
	})
	return f, c.WriteTransactionRequest{
		IdempotencyKey: c.NewID(),
		Operations: []c.TransactionOperation{
			transactionCreate(nodes, "object-a", "A"),
			transactionCreate(nodes, "object-b", "B"),
			transactionCreate(contexts, "object-x", "X"),
		},
		Links: []c.TransactionLinkCreate{{
			LinkID: link.Definition.ID, ClientKey: "edge-x",
			Source: c.TransactionEndpoint{ClientKey: "object-a"}, Target: c.TransactionEndpoint{ClientKey: "object-b"},
			ContextRef: &c.TransactionResultReference{ClientKey: "object-x"},
		}},
	}
}

func seedTransactionContext(t *testing.T, f *transactionFixture) c.WriteResult {
	t.Helper()
	seed := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(),
		Operations: []c.TransactionOperation{transactionCreate(f.second.Definition.ID, "seed", "SEED")},
	}, false, 200)
	if !seed.Committed || len(seed.Results) != 1 {
		t.Fatalf("seed context: %+v", seed.Error)
	}
	return seed.Results[0]
}

func checkContextRefReplay(t *testing.T, f *transactionFixture, body c.WriteTransactionRequest, original c.WriteTransactionResult) {
	t.Helper()
	before := transactionLinkCounts(t, f, body.Links[0].LinkID)
	for _, lookup := range []bool{true, false} {
		got := f.transaction(body, lookup, 200)
		if !got.Replayed || !got.Committed || digest(got.Results) != digest(original.Results) ||
			digest(got.LinkResults) != digest(original.LinkResults) || transactionLinkCounts(t, f, body.Links[0].LinkID) != before {
			t.Fatalf("context receipt or stored data changed on recovery (lookup=%v)", lookup)
		}
	}
}

func checkContextRefRollback(t *testing.T, f *transactionFixture, body c.WriteTransactionRequest) string {
	t.Helper()
	want := transactionLinkCounts(t, f, body.Links[0].LinkID)
	want[3]++ // Only the failed receipt may survive.
	var code string
	for i, lookup := range []bool{false, true, false} {
		got := f.transaction(body, lookup, 200)
		if !got.Atomic || got.Committed || got.Status != "failed" || got.Error == nil || got.Error.Code == "" ||
			got.Replayed != (i > 0) || len(got.Results) != 0 || len(got.LinkResults) != 0 ||
			transactionLinkCounts(t, f, body.Links[0].LinkID) != want {
			t.Fatalf("expected durable rollback of objects, edges and events on attempt %d: %+v", i, got.Error)
		}
		if i > 0 && got.Error.Code != code {
			t.Fatalf("recovery changed failure from %s to %s", code, got.Error.Code)
		}
		code = got.Error.Code
	}
	return code
}

func TestTransactionContextRefCommitAndRecovery(t *testing.T) {
	for _, topology := range []string{"tree", "dag"} {
		t.Run(topology, func(t *testing.T) {
			f, body := newContextRefTransaction(t, topology)
			linkID := body.Links[0].LinkID
			// A→B in X and Y, B→A in Z. Neither uniqueness nor cycles cross contexts.
			for _, suffix := range []string{"y", "z"} {
				key := "object-" + suffix
				body.Operations = append(body.Operations, transactionCreate(f.second.Definition.ID, key, suffix))
				edge := body.Links[0]
				edge.ClientKey, edge.ContextRef = "edge-"+suffix, &c.TransactionResultReference{ClientKey: key}
				if suffix == "z" {
					edge.Source, edge.Target = edge.Target, edge.Source
				}
				body.Links = append(body.Links, edge)
			}
			before := transactionLinkCounts(t, f, linkID)
			if unseen := f.transaction(body, true, 200); unseen.Status != "not_found" || unseen.Replayed || transactionLinkCounts(t, f, linkID) != before {
				t.Fatal("status lookup materialized a context or receipt")
			}
			got := f.transaction(body, false, 200)
			if !got.Atomic || !got.Committed || got.Replayed || got.Status != "committed" || len(got.Results) != 5 || len(got.LinkResults) != 3 {
				t.Fatalf("context transaction failed: %+v", got.Error)
			}
			if after := transactionLinkCounts(t, f, linkID); after != [5]int{before[0] + 2, before[1] + 3, before[2] + 8, before[3] + 1, before[4] + 3} {
				t.Fatalf("unexpected context transaction counts: %v", after)
			}
			ids := map[string]string{}
			for _, row := range got.Results {
				ids[row.ClientKey] = row.ID
			}
			for i, result := range got.LinkResults {
				req, edge := body.Links[i], result.Instance
				if result.ClientKey != req.ClientKey || edge.LinkID != linkID || edge.ETag == "" ||
					edge.SourceID != ids[req.Source.ClientKey] || edge.TargetID != ids[req.Target.ClientKey] ||
					edge.ContextID == "" || edge.ContextID != ids[req.ContextRef.ClientKey] {
					t.Fatalf("edge %d did not use the requested object results", i)
				}
				var stored string
				if err := f.engine.DB().QueryRow("SELECT context_id FROM "+quote(linkTableName(linkID))+" WHERE tenant_id=? AND id=?", f.p.TenantID, edge.ID).Scan(&stored); err != nil || stored != edge.ContextID {
					t.Fatalf("edge %d stored a different context: %v", i, err)
				}
			}
			changed := body
			changed.Links = append([]c.TransactionLinkCreate(nil), body.Links...)
			changed.Links[0].ContextRef = body.Links[2].ContextRef
			f.transaction(changed, true, 409)
			f.transaction(changed, false, 409)
			checkContextRefReplay(t, f, body, got)
		})
	}
}

func TestTransactionContextRefUpsert(t *testing.T) {
	f, body := newContextRefTransaction(t, "dag")
	seed := seedTransactionContext(t, f)
	upsert := func(client, code, etag string) c.TransactionOperation {
		return c.TransactionOperation{SchemaID: f.second.Definition.ID, ClientKey: client, Operation: "upsert", IfMatch: etag,
			Match:  &c.WriteMatch{IndexID: f.second.Definition.Schema.Indexes[0].ID, Values: map[string]json.RawMessage{testFieldCode: raw(code)}},
			Values: map[string]json.RawMessage{testFieldDept: raw("D2")}}
	}
	body.Operations[2] = upsert("object-x", "SEED", `"`+seed.ETag+`"`)
	body.Operations = append(body.Operations, upsert("object-y", "NEW", ""))
	other := body.Links[0]
	other.ClientKey, other.ContextRef = "edge-y", &c.TransactionResultReference{ClientKey: "object-y"}
	body.Links = append(body.Links, other)
	got := f.transaction(body, false, 200)
	if !got.Committed || len(got.Results) != 4 || len(got.LinkResults) != 2 ||
		got.Results[2].Outcome != "updated" || got.Results[2].ID != seed.ID || got.LinkResults[0].Instance.ContextID != seed.ID ||
		got.Results[3].Outcome != "created" || got.Results[3].ID == seed.ID || got.LinkResults[1].Instance.ContextID != got.Results[3].ID {
		t.Fatalf("upsert did not bind the matched and newly created contexts: %+v", got.Error)
	}
	checkContextRefReplay(t, f, body, got)
}

func TestTransactionContextRefInvalidSelectors(t *testing.T) {
	f, base := newContextRefTransaction(t, "tree")
	seed := seedTransactionContext(t, f)
	unscoped := f.addLinkDefinition(t, "1:N", "tree")
	for _, name := range []string{"both", "neither", "empty", "unknown", "wrong_schema", "unscoped", "update", "delete"} {
		body := base
		body.IdempotencyKey = c.NewID()
		body.Operations = append([]c.TransactionOperation(nil), base.Operations...)
		edge := base.Links[0]
		switch name {
		case "both":
			edge.ContextID = seed.ID
		case "neither":
			edge.ContextRef = nil
		case "empty":
			edge.ContextRef = &c.TransactionResultReference{}
		case "unknown":
			edge.ContextRef = &c.TransactionResultReference{ClientKey: "seed"}
		case "wrong_schema":
			edge.ContextRef = &c.TransactionResultReference{ClientKey: edge.Source.ClientKey}
		case "unscoped":
			edge.LinkID = unscoped.Definition.ID
		case "update", "delete":
			body.Operations[2] = c.TransactionOperation{ClientKey: "object-x", SchemaID: seed.SchemaID, Operation: name, ID: seed.ID, IfMatch: `"` + seed.ETag + `"`}
			if name == "update" {
				body.Operations[2].Values = map[string]json.RawMessage{testFieldDept: raw("D2")}
			}
		}
		body.Links = []c.TransactionLinkCreate{edge}
		t.Logf("invalid selector: %s", name)
		f.transaction(body, true, 422)
		want := "invalid_link_context"
		switch name {
		case "unknown", "wrong_schema", "update", "delete":
			want = "invalid_transaction_endpoint"
		}
		if code := checkContextRefRollback(t, f, body); code != want {
			t.Fatalf("%s returned %s, want %s", name, code, want)
		}
	}
}

func TestTransactionContextRefCycleRollback(t *testing.T) {
	for _, topology := range []string{"tree", "dag"} {
		t.Run(topology, func(t *testing.T) {
			f, body := newContextRefTransaction(t, topology)
			reverse := body.Links[0]
			reverse.ClientKey = "reverse"
			reverse.Source, reverse.Target = reverse.Target, reverse.Source
			body.Links = append(body.Links, reverse)
			if code := checkContextRefRollback(t, f, body); code != "link_topology_conflict" {
				t.Fatalf("same-context cycle returned %s", code)
			}
		})
	}
}

func checkContextRefRecoveryDenied(t *testing.T, f *transactionFixture, body c.WriteTransactionRequest, status int) {
	t.Helper()
	before := transactionLinkCounts(t, f, body.Links[0].LinkID)
	f.transaction(body, true, status)
	f.transaction(body, false, status)
	if transactionLinkCounts(t, f, body.Links[0].LinkID) != before {
		t.Fatal("denied recovery changed the transaction state")
	}
}

func TestTransactionContextRefReadScope(t *testing.T) {
	f, body := newContextRefTransaction(t, "tree")
	// Leave both endpoint reads and all object writes unrestricted.
	setContextRead := func(allow bool, dept string) {
		cfg := f.core.cfg
		base := cfg.Authorizer
		cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			d, err := base.Authorize(ctx, p, req)
			if req.Operation == "instance.read" && req.ResourceID == f.second.Definition.ID {
				d.Allow = allow
				if dept != "" {
					d.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw(dept)}
				}
			}
			return d, err
		})
		f.handler = NewHandler(cfg)
	}
	setContextRead(false, "")
	if code := checkContextRefRollback(t, f, body); code != "forbidden" {
		t.Fatalf("missing context read returned %s", code)
	}
	body.IdempotencyKey = c.NewID()
	setContextRead(true, "D2")
	if code := checkContextRefRollback(t, f, body); code != "forbidden_row" {
		t.Fatalf("hidden context result returned %s", code)
	}

	body.IdempotencyKey = c.NewID()
	setContextRead(true, "")
	original := f.transaction(body, false, 200)
	if !original.Committed || len(original.Results) != 3 || len(original.LinkResults) != 1 {
		t.Fatalf("context creation failed: %+v", original.Error)
	}
	setContextRead(false, "")
	checkContextRefRecoveryDenied(t, f, body, 403)
	setContextRead(true, "D1")
	checkContextRefReplay(t, f, body, original)

	row := original.Results[2]
	move := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{{
		SchemaID: row.SchemaID, ClientKey: "move", Operation: "update", ID: row.ID,
		IfMatch: `"` + row.ETag + `"`, Values: map[string]json.RawMessage{testFieldDept: raw("D2")},
	}}}
	if updated := f.transaction(move, false, 200); !updated.Committed {
		t.Fatalf("context update failed: %+v", updated.Error)
	}
	// D1 permits only the saved row. D2 permits only the current row.
	checkContextRefRecoveryDenied(t, f, body, 404)
	setContextRead(true, "D2")
	checkContextRefRecoveryDenied(t, f, body, 403)
	setContextRead(true, "")
	checkContextRefReplay(t, f, body, original)
}

func TestTransactionContextRefChangedOrDeletedEdge(t *testing.T) {
	f, body := newContextRefTransaction(t, "dag")
	other := seedTransactionContext(t, f)
	original := f.transaction(body, false, 200)
	if !original.Committed || len(original.Results) != 3 || len(original.LinkResults) != 1 {
		t.Fatalf("context creation failed: %+v", original.Error)
	}
	row, edge := original.Results[2], original.LinkResults[0].Instance
	remove := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{{
		SchemaID: row.SchemaID, ClientKey: "remove", Operation: "delete", ID: row.ID, IfMatch: `"` + row.ETag + `"`,
	}}}
	if denied := f.transaction(remove, false, 200); denied.Committed || denied.Error == nil || denied.Error.Code != "link_restrict" {
		t.Fatalf("deleting a referenced context: %+v", denied.Error)
	}

	// Change only the physical context. The endpoints, edge ID and ETag still match.
	moveEdge := func(from, to string) {
		t.Helper()
		res, err := f.engine.DB().Exec("UPDATE "+quote(linkTableName(edge.LinkID))+" SET context_id=? WHERE tenant_id=? AND id=? AND context_id=?",
			to, f.p.TenantID, edge.ID, from)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("expected one context change, got %d: %v", n, err)
		}
	}
	moveEdge(row.ID, other.ID)
	checkContextRefRecoveryDenied(t, f, body, 404)
	moveEdge(other.ID, row.ID)
	checkContextRefReplay(t, f, body, original)

	deletion := deleteTransactionEdge(original.LinkResults[0])
	deletion.ContextID = row.ID
	unlink := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), LinkDeletes: []c.TransactionLinkDelete{deletion}}
	if got := f.transaction(unlink, false, 200); !got.Committed || len(got.LinkDeleteResults) != 1 || got.LinkDeleteResults[0].Instance.ContextID != row.ID {
		t.Fatalf("context edge deletion failed: %+v", got.Error)
	}
	checkContextRefRecoveryDenied(t, f, body, 404)
	remove.IdempotencyKey = c.NewID()
	if got := f.transaction(remove, false, 200); !got.Committed {
		t.Fatalf("unreferenced context deletion failed: %+v", got.Error)
	}
	checkContextRefRecoveryDenied(t, f, body, 404)
}

func TestTransactionContextRefExplicitContextID(t *testing.T) {
	f, body := newContextRefTransaction(t, "tree")
	seed := seedTransactionContext(t, f)
	body.Operations = body.Operations[:2]
	body.Links[0].ContextRef, body.Links[0].ContextID = nil, seed.ID
	got := f.transaction(body, false, 200)
	if !got.Committed || len(got.Results) != 2 || len(got.LinkResults) != 1 || got.LinkResults[0].Instance.ContextID != seed.ID {
		t.Fatalf("existing contextId transaction failed: %+v", got.Error)
	}
	checkContextRefReplay(t, f, body, got)
}
