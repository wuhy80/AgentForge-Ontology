package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLManagedTransactionReceipts(t *testing.T) {
	testManagedTransactionReceipts(t, "mysql")
}

func TestPostgreSQLManagedTransactionReceipts(t *testing.T) {
	testManagedTransactionReceipts(t, "postgresql")
}

func managedReceiptRequest(f *managedRelationFixture) c.WriteTransactionRequest {
	right := transactionCreate(f.right.ID, "right", "RIGHT")
	right.ValueRefs = map[string]c.TransactionResultReference{testRefID: {ClientKey: "left"}}
	return c.WriteTransactionRequest{
		IdempotencyKey: c.NewID(),
		Operations:     []c.TransactionOperation{transactionCreate(f.left.ID, "left", "LEFT"), right},
		Links: []c.TransactionLinkCreate{{
			LinkID: f.edge.ID, ClientKey: "edge",
			Source: c.TransactionEndpoint{ClientKey: "left"}, Target: c.TransactionEndpoint{ClientKey: "right"},
		}},
	}
}

// A process admits one public request at a time. Model another Data worker
// with the same physical tables, definitions, subject and initial grants.
// This also exposes the precommit guard, which has no public HTTP parameter.
func managedReceiptWorker(t *testing.T, f *managedRelationFixture, extra ...c.Definition) (*handler, c.Principal) {
	t.Helper()
	worker := newTransactionLinkFixture(t)
	worker.h.cfg.Engine = f.engine
	worker.p = c.Principal{TenantID: f.left.TenantID, Subject: "read-test"}
	worker.definitions = map[string]c.CurrentDefinition{}
	for _, d := range append([]c.Definition{f.left, f.right, f.edge}, extra...) {
		worker.definitions[d.ID] = c.CurrentDefinition{Definition: d, Status: "active", ETag: digest(d)}
	}
	worker.authorize = func(c.AuthorizationRequest) c.Decision {
		return c.Decision{Allow: true, State: "initial", ReadFields: []string{"*"}, WriteFields: []string{"*"}}
	}
	return worker.h, worker.p
}

// Enter the transaction HTTP handler concurrently without serializing on the
// process-wide queue. Each request decodes its own copy of the intent.
func raceManagedReceipts(t *testing.T, f *managedRelationFixture, bodies ...c.WriteTransactionRequest) []*httptest.ResponseRecorder {
	t.Helper()
	h, p := managedReceiptWorker(t, f)
	serve := h.writeTransactionHTTP(false)
	ctx := platform.WithSessionUser(platform.WithPrincipal(t.Context(), p), c.User{ID: p.Subject, TenantID: p.TenantID, Enabled: true})
	responses := make([]*httptest.ResponseRecorder, len(bodies))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, body := range bodies {
		req := httptest.NewRequestWithContext(ctx, "POST", "/data/transactions", bytes.NewReader(mustMutationJSON(t, body)))
		req.Header.Set("Content-Type", "application/json")
		responses[i] = httptest.NewRecorder()
		wg.Go(func() {
			<-start
			serve(responses[i], req)
		})
	}
	close(start)
	wg.Wait()
	return responses
}

func checkManagedReceipt(t *testing.T, body c.WriteTransactionRequest, got c.WriteTransactionResult, failure string) {
	t.Helper()
	if !got.Atomic || len(got.LinkDeleteResults) != 0 {
		t.Fatal("expected an atomic transaction receipt without deletions")
	}
	if failure != "" {
		if got.Status != "failed" || got.Committed || got.Error == nil || got.Error.Code != failure || len(got.Results)+len(got.LinkResults) != 0 {
			t.Fatalf("expected failed receipt %q without partial results", failure)
		}
		return
	}
	if got.Status != "committed" || !got.Committed || got.Error != nil || len(got.Results) != 2 || len(got.LinkResults) != 1 {
		t.Fatal("expected both object creations and one Link in a committed receipt")
	}
	for i, row := range got.Results {
		op := body.Operations[i]
		if row.SchemaID != op.SchemaID || row.ClientKey != op.ClientKey || row.Outcome != "created" ||
			!uuidPattern.MatchString(row.ID) || !uuidPattern.MatchString(row.ETag) || !bytes.Equal(row.Values[testFieldCode], op.Values[testFieldCode]) {
			t.Fatalf("incorrect created object or intent at position %d", i)
		}
	}
	left, right, link := got.Results[0], got.Results[1], got.LinkResults[0]
	edge := link.Instance
	if !bytes.Equal(right.Values[testRefID], raw(left.ID)) || link.ClientKey != body.Links[0].ClientKey ||
		edge.LinkID != body.Links[0].LinkID || edge.SourceID != left.ID || edge.TargetID != right.ID ||
		!uuidPattern.MatchString(edge.ID) || !uuidPattern.MatchString(edge.ETag) {
		t.Fatal("receipt lost the generated object reference or Link identity")
	}
}

func replayManagedReceipt(t *testing.T, f *managedRelationFixture, body c.WriteTransactionRequest, first c.WriteTransactionResult) {
	t.Helper()
	if first.Replayed {
		t.Fatal("first response was already a replay")
	}
	first.Replayed = true
	for _, lookup := range []bool{true, false} {
		if got := f.transaction(t, body, lookup, 200); digest(got) != digest(first) {
			t.Fatalf("transaction receipt changed on HTTP recovery (lookup=%t)", lookup)
		}
	}
}

func rejectManagedReceipt(t *testing.T, f *managedRelationFixture, body c.WriteTransactionRequest, lookup bool, status int, code string, hidden ...string) {
	t.Helper()
	path := "/data/transactions"
	if lookup {
		path += "/status"
	}
	var payload json.RawMessage
	f.request(t, "POST", path, body, nil, status, &payload)
	var failure c.Error
	if json.Unmarshal(payload, &failure) != nil || failure.Code != code {
		t.Fatalf("got HTTP error %q, want %q", failure.Code, code)
	}
	for _, value := range hidden {
		if bytes.Contains(payload, []byte(value)) {
			t.Fatal("rejected request disclosed a previous transaction result")
		}
	}
}

func testManagedTransactionReceipts(t *testing.T, driver string) {
	setup := func(t *testing.T) (*managedRelationFixture, c.WriteTransactionRequest) {
		t.Helper()
		f := newManagedTransactionFixture(t, driver, nil)
		return f, managedReceiptRequest(f)
	}
	deny := c.Decision{State: "initial"}
	allow := c.Decision{Allow: true, State: "initial", ReadFields: []string{"*"}, WriteFields: []string{"*"}}

	for _, tc := range []struct{ name, failure string }{
		{"ConcurrentSameKey", ""},
		{"ConcurrentPreflightFailure", "invalid_transaction_endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, body := setup(t)
			if tc.failure != "" {
				body.Links[0].Target.ClientKey = "left"
				rejectManagedReceipt(t, f, body, true, 422, tc.failure)
			} else if missing := f.transaction(t, body, true, 200); missing.Status != "not_found" || missing.Committed || missing.Replayed {
				t.Fatal("lookup of an unused key returned a terminal receipt")
			}
			f.txCounts(t, 0, 0, 0, 0, 0, 0)

			var first c.WriteTransactionResult
			fresh := 0
			for _, w := range raceManagedReceipts(t, f, body, body, body, body) {
				if w.Code != 200 {
					t.Fatalf("same-key request returned HTTP %d (%s)", w.Code, mutationDecode[c.Error](t, w).Code)
				}
				got := mutationDecode[c.WriteTransactionResult](t, w)
				checkManagedReceipt(t, body, got, tc.failure)
				if !got.Replayed {
					fresh++
				}
				got.Replayed = false
				if first.Status != "" && digest(got) != digest(first) {
					t.Fatal("same-key requests returned different terminal receipts")
				}
				first = got
			}
			if fresh != 1 {
				t.Fatalf("got %d original responses, want exactly one", fresh)
			}
			replayManagedReceipt(t, f, body, first)
			if tc.failure != "" {
				body.Links[0].Target.ClientKey = "right"
				for _, lookup := range []bool{true, false} {
					rejectManagedReceipt(t, f, body, lookup, 409, "idempotency_conflict")
				}
				f.txCounts(t, 0, 0, 0, 0, 0, 1)
			} else {
				f.txCounts(t, 1, 1, 1, 2, 3, 1)
			}
		})
	}

	t.Run("ConcurrentDifferentIntents", func(t *testing.T) {
		f, body := setup(t)
		other := managedReceiptRequest(f)
		other.IdempotencyKey = body.IdempotencyKey
		other.Operations[0].Values[testFieldCode] = raw("OTHER")
		intents := []c.WriteTransactionRequest{body, other}
		responses := raceManagedReceipts(t, f, intents...)
		winner := 0
		if responses[1].Code == 200 {
			winner = 1
		}
		win, lose := responses[winner], responses[1-winner]
		if win.Code != 200 || lose.Code != 409 || mutationDecode[c.Error](t, lose).Code != "idempotency_conflict" {
			t.Fatalf("expected one commit and one intent conflict, got %d and %d", win.Code, lose.Code)
		}
		first := mutationDecode[c.WriteTransactionResult](t, win)
		checkManagedReceipt(t, intents[winner], first, "")
		changedLink := managedReceiptRequest(f)
		changedLink.IdempotencyKey = body.IdempotencyKey
		changedLink.Operations = intents[winner].Operations
		changedLink.Links[0].ClientKey = "other-edge"
		for _, lookup := range []bool{true, false} {
			rejectManagedReceipt(t, f, intents[1-winner], lookup, 409, "idempotency_conflict")
			rejectManagedReceipt(t, f, changedLink, lookup, 409, "idempotency_conflict")
		}
		replayManagedReceipt(t, f, intents[winner], first)
		f.txCounts(t, 1, 1, 1, 2, 3, 1)
	})

	t.Run("DeniedPreflightStaysFailed", func(t *testing.T) {
		f, body := setup(t)
		f.set(t, "link.create", f.edge.ID, deny)
		rejectManagedReceipt(t, f, body, true, 403, "forbidden")
		f.txCounts(t, 0, 0, 0, 0, 0, 0)
		first := f.transaction(t, body, false, 200)
		checkManagedReceipt(t, body, first, "forbidden")
		replayManagedReceipt(t, f, body, first)
		f.set(t, "link.create", f.edge.ID, allow)
		replayManagedReceipt(t, f, body, first)
		f.txCounts(t, 0, 0, 0, 0, 0, 1)
	})

	t.Run("CommittedReceiptSurvivesRejection", func(t *testing.T) {
		f, body := setup(t)
		first := f.transaction(t, body, false, 200)
		checkManagedReceipt(t, body, first, "")
		hidden := []string{first.Results[0].ID, first.Results[1].ID, first.LinkResults[0].Instance.ID, first.LinkResults[0].Instance.ETag}
		for _, grant := range []struct{ op, id string }{{"instance.create", f.left.ID}, {"link.create", f.edge.ID}} {
			f.set(t, grant.op, grant.id, deny)
			for _, lookup := range []bool{true, false} {
				rejectManagedReceipt(t, f, body, lookup, 403, "forbidden", hidden...)
			}
			f.set(t, grant.op, grant.id, allow)
			replayManagedReceipt(t, f, body, first)
		}
		f.txCounts(t, 1, 1, 1, 2, 3, 1)
	})

	t.Run("PrecommitRevocation", func(t *testing.T) {
		f, body := setup(t)
		h, p := managedReceiptWorker(t, f)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		calls := 0
		first, err := h.executeGuardedWriteTransaction(ctx, p, body, false, func(context.Context) error {
			calls++
			if calls == 2 {
				return problem(401, "session_revoked", "会话已撤销")
			}
			return nil
		})
		if err != nil || calls != 2 {
			t.Fatalf("precommit guard called %d times, error %T", calls, err)
		}
		checkManagedReceipt(t, body, first, "session_revoked")
		replayManagedReceipt(t, f, body, first)
		f.txCounts(t, 0, 0, 0, 0, 0, 1)
	})

	for _, stage := range []string{"GuardUnavailable", "ProgressError", "ProgressCanceled"} {
		t.Run(stage, func(t *testing.T) {
			f, body := setup(t)
			h, p := managedReceiptWorker(t, f)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			fault := errors.New("transient callback error")
			calls := 0
			var err error
			if stage == "GuardUnavailable" {
				_, err = h.executeGuardedWriteTransaction(ctx, p, body, false, func(context.Context) error {
					calls++
					if calls == 2 {
						return fault
					}
					return nil
				})
				if calls != 2 {
					t.Fatalf("guard called %d times", calls)
				}
			} else {
				_, err = h.executeWriteTransactionWithProgress(ctx, p, body, false, nil, func(txCtx context.Context, tx *sql.Tx) error {
					calls++
					if tx == nil || txCtx.Err() != nil {
						return errors.New("missing live progress transaction")
					}
					if stage == "ProgressCanceled" {
						cancel()
						return txCtx.Err()
					}
					return fault
				})
				if calls != 1 {
					t.Fatalf("progress called %d times", calls)
				}
				if stage == "ProgressCanceled" {
					fault = context.Canceled
				}
			}
			if !errors.Is(err, fault) {
				t.Fatalf("callback error not propagated (%T)", err)
			}
			f.txCounts(t, 0, 0, 0, 0, 0, 0)
			if got := f.transaction(t, body, true, 200); got.Status != "not_found" || got.Replayed || got.Committed {
				t.Fatal("interrupted callback left a terminal receipt")
			}
			first := f.transaction(t, body, false, 200)
			checkManagedReceipt(t, body, first, "")
			replayManagedReceipt(t, f, body, first)
			f.txCounts(t, 1, 1, 1, 2, 3, 1)
		})
	}
}
