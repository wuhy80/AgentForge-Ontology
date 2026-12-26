package data

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedComposition(t *testing.T) {
	testManagedComposition(t, "mysql")
}

func TestPostgreSQLManagedComposition(t *testing.T) {
	testManagedComposition(t, "postgresql")
}

func testManagedComposition(t *testing.T, driver string) {
	postgres := driver == "postgresql"
	setup := func(t *testing.T, required bool) (*managedRelationFixture, linkMutationClient) {
		t.Helper()
		f := newManagedTransactionFixture(t, driver, func(link *c.Link) {
			link.Cardinality, link.Composition, link.RequiredOwner = "1:N", true, required
		})
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for _, table := range []string{"af_data_composition_owners", "af_data_composition_locks", "af_data_idempotency", "af_data_write_receipts"} {
				stmt := managedSQL("DELETE FROM "+table+" WHERE tenant_id=?", postgres)
				if _, err := f.engine.DB().ExecContext(ctx, stmt, f.left.TenantID); err != nil {
					t.Errorf("clean up composition fixture %s: %T", table, err)
				}
			}
		})
		return f, linkMutationClient{managedRelationFixture: f, t: t, base: "/data/links/" + f.edge.ID + "/instances"}
	}

	// A second physical Link shares the endpoints but has its own unique
	// indexes. Supply both current definitions to the same HTTP handler.
	addLink := func(t *testing.T, f *managedRelationFixture, composition bool) linkMutationClient {
		t.Helper()
		def, link := f.edge, *f.edge.Link
		def.ID, def.Name, def.Link = c.NewID(), "其他关联", &link
		link.ForwardName, link.ReverseName = "其他目标", "其他来源"
		link.Composition, link.RequiredOwner = composition, false
		f.createLink(t, def)
		meta := newTransactionLinkFixture(t)
		meta.p.TenantID = f.left.TenantID
		meta.definitions = map[string]c.CurrentDefinition{}
		for _, d := range []c.Definition{f.left, f.right, f.edge, def} {
			meta.definitions[d.ID] = c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"}
		}
		meta.h.cfg.Engine, meta.h.cfg.CursorSecret = f.engine, c.NewID()
		f.app = NewHandler(meta.h.cfg)
		other := &managedRelationFixture{managedReadFixture: f.managedReadFixture, left: f.left, right: f.right, edge: def}
		return linkMutationClient{managedRelationFixture: other, t: t, base: "/data/links/" + def.ID + "/instances"}
	}

	owners := func(t *testing.T, f *managedRelationFixture, want ...c.LinkInstance) {
		t.Helper()
		const count = "SELECT COUNT(*) FROM af_data_composition_owners WHERE tenant_id=?"
		var n int
		if err := f.engine.DB().QueryRowContext(t.Context(), managedSQL(count, postgres), f.left.TenantID).Scan(&n); err != nil || n != len(want) {
			t.Fatalf("owner registrations got %d want %d (%T)", n, len(want), err)
		}
		const exact = count + " AND whole_schema=? AND whole_id=? AND part_schema=? AND part_id=? AND link_id=? AND edge_id=?"
		for _, edge := range want {
			err := f.engine.DB().QueryRowContext(t.Context(), managedSQL(exact, postgres),
				f.left.TenantID, f.left.ID, edge.SourceID, f.right.ID, edge.TargetID, edge.LinkID, edge.ID).Scan(&n)
			if err != nil || n != 1 {
				t.Fatalf("owner registration differs from committed edge (%T)", err)
			}
		}
	}

	transfer := func(f *managedRelationFixture, old c.TransactionLinkResult) c.WriteTransactionRequest {
		return c.WriteTransactionRequest{
			IdempotencyKey: c.NewID(),
			LinkDeletes:    []c.TransactionLinkDelete{deleteTransactionEdge(old)},
			Operations:     []c.TransactionOperation{transactionCreate(f.left.ID, "whole", "C")},
			Links: []c.TransactionLinkCreate{{
				LinkID: f.edge.ID, ClientKey: "move",
				Source: c.TransactionEndpoint{ClientKey: "whole"}, Target: c.TransactionEndpoint{ID: old.Instance.TargetID},
			}},
		}
	}

	t.Run("BatchOwnership", func(t *testing.T) {
		f, first := setup(t, false)
		other := addLink(t, f, true)
		a, b, x, y := c.NewID(), c.NewID(), c.NewID(), c.NewID()
		f.add(t, f.left, a, "A", "D1", nil)
		f.add(t, f.left, b, "B", "D1", nil)
		f.add(t, f.right, x, "X", "D1", nil)
		f.add(t, f.right, y, "Y", "D1", nil)
		// Separate physical tables have no shared uniqueness constraint.
		// The second claim must see the first one in the same attempt.
		body := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Links: []c.TransactionLinkCreate{
			{LinkID: f.edge.ID, ClientKey: "left", Source: c.TransactionEndpoint{ID: a}, Target: c.TransactionEndpoint{ID: x}},
			{LinkID: other.edge.ID, ClientKey: "right", Source: c.TransactionEndpoint{ID: b}, Target: c.TransactionEndpoint{ID: x}},
		}}
		failMixedTransaction(t, f, body, "link_topology_conflict")
		owners(t, f)
		first.facts(a, "")
		other.facts(b, "")
		body.IdempotencyKey = c.NewID()
		body.Links[1].Target.ID = y
		out := commitMixedTransaction(t, f, body)
		replayMixedTransaction(t, f, body, out)
		owners(t, f, out.LinkResults[0].Instance, out.LinkResults[1].Instance)
		first.facts(a, "", out.LinkResults[0].Instance)
		other.facts(b, "", out.LinkResults[1].Instance)
	})

	t.Run("UniqueOwnership", func(t *testing.T) {
		f, first := setup(t, false)
		other := addLink(t, f, true)
		a, b, part := c.NewID(), c.NewID(), c.NewID()
		f.add(t, f.left, a, "A", "D1", nil)
		f.add(t, f.left, b, "B", "D1", nil)
		f.add(t, f.right, part, "P", "D1", nil)
		old := first.create(c.LinkWriteRequest{SourceID: a, TargetID: part})
		owners(t, f, old)
		claim := c.LinkWriteRequest{SourceID: b, TargetID: part}
		other.reject("POST", "", claim, "", 409, "link_topology_conflict")
		first.reject("DELETE", "/"+old.ID, nil, strconv.Quote(c.NewID()), 412, "precondition_failed")
		owners(t, f, old)
		first.facts(a, "", old)
		other.facts(b, "")
		f.txCounts(t, 2, 1, 1, 0, 1, 0)

		f.request(t, "DELETE", first.base+"/"+old.ID, nil, map[string]string{"If-Match": strconv.Quote(old.ETag)}, 204, nil)
		owners(t, f)
		next := other.create(claim)
		owners(t, f, next)
		first.facts(a, "")
		other.facts(b, "", next)
		first.checkEvents(1, 0, 1)
		other.checkEvents(1, 0, 0)
		f.txCounts(t, 2, 1, 0, 0, 3, 0)
		other.txCounts(t, 2, 1, 1, 0, 3, 0)
	})

	t.Run("ConcurrentCycle", func(t *testing.T) {
		// A -> B and C -> D already exist. B -> C and D -> A touch disjoint
		// Schema and Link gates, but only one may commit across the tenant.
		f, _ := setup(t, false)
		models := []c.Definition{f.left, f.right, f.left, f.right}
		ids := []string{c.NewID(), c.NewID(), c.NewID(), c.NewID()}
		for i := range models {
			if i >= 2 {
				models[i].ID = c.NewID()
				createManagedReadTable(t, f.engine, models[i])
			}
			f.add(t, models[i], ids[i], "A", "D1", nil)
		}
		edges := []c.Definition{f.edge, f.edge, f.edge, f.edge}
		requests := make([]c.WriteTransactionRequest, len(edges))
		for i := range edges {
			next := (i + 1) % len(edges)
			if i > 0 {
				link := *f.edge.Link
				link.SourceSchemaID, link.TargetSchemaID = models[i].ID, models[next].ID
				edges[i].ID, edges[i].Link = c.NewID(), &link
				f.createLink(t, edges[i])
			}
			requests[i] = c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Links: []c.TransactionLinkCreate{{
				LinkID: edges[i].ID, ClientKey: "claim", Source: c.TransactionEndpoint{ID: ids[i]},
				Target: c.TransactionEndpoint{ID: ids[next]},
			}}}
		}
		worker := newTransactionLinkFixture(t)
		worker.p = c.Principal{TenantID: f.left.TenantID, Subject: "read-test"}
		worker.h.cfg.Engine = f.engine
		for _, d := range append(models, edges...) {
			worker.definitions[d.ID] = c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"}
		}
		f.app = NewHandler(worker.h.cfg)
		commitMixedTransaction(t, f, requests[0])
		commitMixedTransaction(t, f, requests[2])
		var wg sync.WaitGroup
		start := make(chan struct{})
		var results [2]c.WriteTransactionResult
		var errs [2]error
		for i, index := range []int{1, 3} {
			wg.Go(func() {
				<-start
				results[i], errs[i] = worker.h.executeWriteTransaction(t.Context(), worker.p, requests[index], false)
			})
		}
		close(start)
		wg.Wait()
		wins := 0
		for i, result := range results {
			if errs[i] != nil || result.Replayed || !result.Atomic {
				t.Fatalf("failed to obtain atomic result (%T)", errs[i])
			}
			if result.Committed && len(result.LinkResults) == 1 && result.Status == "committed" {
				wins++
			} else if result.Status != "failed" || result.Error == nil || result.Error.Code != "link_topology_conflict" || len(result.LinkResults) != 0 {
				t.Fatal("expected a topology conflict for the closing edge")
			}
			// The direct worker result may have empty slices that the HTTP
			// protocol omits. Compare the full serialized representations.
			result.Replayed = true
			for _, lookup := range []bool{true, false} {
				got := f.transaction(t, requests[2*i+1], lookup, 200)
				if digest(got) != digest(result) {
					t.Fatal("concurrent ownership receipt changed on replay")
				}
			}
		}
		if wins != 1 {
			t.Fatal("expected exactly one winning claim")
		}
		for _, d := range edges {
			if err := verifyPlatformComposition(t.Context(), f.engine.DB(), d, false, postgres); err != nil {
				t.Fatalf("inconsistent composition forest (%T)", err)
			}
		}
		f.txCounts(t, 1, 1, 1, 0, 3, 4)
	})

	t.Run("TransferAndRollback", func(t *testing.T) {
		f, client := setup(t, false)
		old := commitMixedTransaction(t, f, mixedTransactionBody(f)).LinkResults[0]
		owners(t, f, old.Instance)
		checkManagedRowPaths(t, f, managedRowSpec(f, "out", ""), [][]string{{old.Instance.SourceID, old.Instance.TargetID}})
		// Fail after releasing the old owner, creating a new whole and
		// registering its claim. The old edge and its ETag must survive.
		conflict := transfer(f, old)
		conflict.Links = append(conflict.Links, c.TransactionLinkCreate{
			LinkID: f.edge.ID, ClientKey: "second-owner",
			Source: c.TransactionEndpoint{ID: old.Instance.SourceID}, Target: c.TransactionEndpoint{ID: old.Instance.TargetID},
		})
		failMixedTransaction(t, f, conflict, "link_topology_conflict")
		owners(t, f, old.Instance)
		client.facts(old.Instance.SourceID, "", old.Instance)
		client.checkEvents(1, 0, 0)
		f.txCounts(t, 1, 1, 1, 2, 3, 2)

		move := transfer(f, old)
		out := commitMixedTransaction(t, f, move)
		replayMixedTransaction(t, f, move, out)
		next := out.LinkResults[0].Instance
		owners(t, f, next)
		client.facts(old.Instance.SourceID, "")
		client.facts(next.SourceID, "", next)
		client.checkEvents(2, 0, 1)
		f.txCounts(t, 2, 1, 1, 3, 6, 3)
	})

	t.Run("RequiredOwnerCreation", func(t *testing.T) {
		f, client := setup(t, true)
		reject := func(suffix string, body any) {
			t.Helper()
			var failure c.Error
			f.call(t, "POST", "/data/schemas/"+f.right.ID+"/instances"+suffix, body, 409, &failure)
			if failure.Code != "composition_required" {
				t.Fatalf("unowned part creation returned %q", failure.Code)
			}
		}
		reject("", c.WriteRequest{IdempotencyKey: c.NewID(), Values: mutationValues("B")})
		reject("/upsert", c.UpsertRequest{IdempotencyKey: c.NewID(), Match: c.WriteMatch{ID: c.NewID()}, Values: mutationValues("B")})
		batch := c.BulkWriteRequest{IdempotencyKey: c.NewID(), Items: []c.BulkWriteItem{{ClientKey: "part", Values: mutationValues("B")}}}
		reject("/bulk-create", batch)
		batch.IdempotencyKey, batch.Items[0].Match = c.NewID(), &c.WriteMatch{ID: c.NewID()}
		reject("/bulk-upsert", batch)
		f.txCounts(t, 0, 0, 0, 0, 0, 0)

		// One valid claim cannot cover a second unowned part of the same model.
		body := mixedTransactionBody(f)
		body.Operations = append(body.Operations, transactionCreate(f.right.ID, "second", "P"))
		failMixedTransaction(t, f, body, "composition_required")
		owners(t, f)
		f.txCounts(t, 0, 0, 0, 0, 0, 1)

		body.IdempotencyKey = c.NewID()
		body.Links = append(body.Links, c.TransactionLinkCreate{
			LinkID: f.edge.ID, ClientKey: "second-claim",
			Source: body.Links[0].Source, Target: c.TransactionEndpoint{ClientKey: "second"},
		})
		out := commitMixedTransaction(t, f, body)
		replayMixedTransaction(t, f, body, out)
		edge, second := out.LinkResults[0].Instance, out.LinkResults[1].Instance
		client.reject("DELETE", "/"+edge.ID, nil, strconv.Quote(edge.ETag), 409, "composition_required")
		owners(t, f, edge, second)
		client.facts(edge.SourceID, "", edge, second)
		client.checkEvents(2, 0, 0)
		f.txCounts(t, 1, 2, 2, 3, 5, 2)
	})

	t.Run("RequiredOwnerFinalState", func(t *testing.T) {
		f, client := setup(t, true)
		plain := addLink(t, f, false)
		initial := commitMixedTransaction(t, f, mixedTransactionBody(f))
		part, old := initial.Results[1], initial.LinkResults[0]
		detach := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), LinkDeletes: []c.TransactionLinkDelete{deleteTransactionEdge(old)}}
		failMixedTransaction(t, f, detach, "composition_required")
		owners(t, f, old.Instance)
		f.txCounts(t, 1, 1, 1, 2, 3, 2)

		// A non-composition edge to the same part cannot replace ownership.
		invalid := transfer(f, old)
		invalid.Links[0].LinkID = plain.edge.ID
		failMixedTransaction(t, f, invalid, "composition_required")
		owners(t, f, old.Instance)
		client.facts(old.Instance.SourceID, "", old.Instance)
		plain.checkEvents(0, 0, 0)
		plain.txCounts(t, 1, 1, 0, 2, 3, 3)

		move := transfer(f, old)
		moved := commitMixedTransaction(t, f, move)
		replayMixedTransaction(t, f, move, moved)
		next := moved.LinkResults[0]
		owners(t, f, next.Instance)
		client.facts(next.Instance.SourceID, "", next.Instance)
		f.txCounts(t, 2, 1, 1, 3, 6, 4)

		// A part removed in the same transaction no longer requires an owner.
		remove := c.WriteTransactionRequest{
			IdempotencyKey: c.NewID(),
			LinkDeletes:    []c.TransactionLinkDelete{deleteTransactionEdge(next)},
			Operations: []c.TransactionOperation{{
				SchemaID: f.right.ID, ClientKey: "part", Operation: "delete", ID: part.ID, IfMatch: strconv.Quote(part.ETag),
			}},
		}
		deleted := commitMixedTransaction(t, f, remove)
		replayMixedTransaction(t, f, remove, deleted)
		owners(t, f)
		checkTransactionObject(t, f, deleted.Results[0])
		client.checkEvents(2, 0, 2)
		f.txCounts(t, 2, 0, 0, 4, 8, 5)
	})
}
