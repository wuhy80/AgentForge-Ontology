package execution

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type preparingMemoryStore struct {
	*memoryStore
	failPrepare bool
}

func (s *preparingMemoryStore) Prepare(_ context.Context, r Record) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failPrepare {
		return false, errors.New("prepare failed")
	}
	k := r.TenantID + ":" + r.SubjectID + ":" + r.RequestKey
	old, ok := s.records[k]
	if !ok || old.Invocation.Status != "running" {
		return false, nil
	}
	s.records[k] = cloneRecord(r)
	return true, nil
}
func (s *preparingMemoryStore) Finish(_ context.Context, r Record) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failFinish {
		return false, errors.New("finish failed")
	}
	k := r.TenantID + ":" + r.SubjectID + ":" + r.RequestKey
	old, ok := s.records[k]
	from := "running"
	if r.Transaction != nil {
		from = "committing"
	}
	if !ok || old.Invocation.Status != from {
		return false, nil
	}
	s.records[k] = cloneRecord(r)
	return true, nil
}

type dataPlanRunner struct {
	*fakeRunner
	result     c.ScriptExecutionResult
	err        error
	checkInput func(map[string]json.RawMessage)
}

func (r *dataPlanRunner) RunWithData(_ context.Context, _ *c.ScriptRuntime, input map[string]json.RawMessage, _ string) (c.ScriptExecutionResult, error) {
	r.calls.Add(1)
	if r.checkInput != nil {
		r.checkInput(input)
	}
	return r.result, r.err
}

type dataClientFunc func(context.Context, c.ExecutionTransactionRequest) (c.WriteTransactionResult, error)

func (f dataClientFunc) Execute(ctx context.Context, r c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
	return f(ctx, r)
}

func dataFixture() (*fixture, *preparingMemoryStore, *dataPlanRunner) {
	f := newFixture()
	f.fn.Function.SideEffects = "dataWrite"
	f.fn.Function.DataWrite = []c.DataWriteCapability{{SchemaID: "schema", Operations: []string{"create"}}}
	f.meta.set(f.fn)
	s := &preparingMemoryStore{memoryStore: f.store}
	r := &dataPlanRunner{fakeRunner: f.runner, result: c.ScriptExecutionResult{Output: map[string]json.RawMessage{"结果": json.RawMessage(`"1.00"`)}, Operations: []c.TransactionOperation{{SchemaID: "schema", Operation: "create", ClientKey: "a", Values: map[string]json.RawMessage{"field": json.RawMessage(`"value"`)}}}}}
	return f, s, r
}
func setDataHandler(f *fixture, s Store, r Runner, client DataTransactionClient) {
	f.h = NewHandler(Config{Store: s, Metadata: f.meta, Authorizer: f.auth, SessionChecker: f.auth, Runner: r, DataTransactions: client})
}

func TestDataWritePlanPersistsBeforeCommitAndRecoversLostResponseWithoutRerun(t *testing.T) {
	f, s, r := dataFixture()
	calls := 0
	client := dataClientFunc(func(ctx context.Context, body c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
		calls++
		stored, err := s.FindID(ctx, "tenant", "user", body.InvocationID)
		if err != nil || stored.Invocation.Status != "committing" || stored.Transaction == nil || len(stored.Invocation.Output) != 0 || len(stored.PreparedOutput) != 1 {
			t.Fatal("Data called before durable preparation")
		}
		if body.Session.Token == "" || body.Transaction.IdempotencyKey != "execution:"+body.InvocationID || body.DefinitionDigest != digest(f.fn) {
			t.Fatal("unbound bridge request")
		}
		if calls == 1 {
			return c.WriteTransactionResult{}, errors.New("response lost after commit")
		}
		if !body.Lookup {
			t.Fatal("GET retried a write")
		}
		return c.WriteTransactionResult{Atomic: true, Committed: true, Status: "committed", Replayed: true}, nil
	})
	setDataHandler(f, s, r, client)
	pending := invocation(t, request(f.h, "POST", "/execution/invocations", "write", validBody), 202)
	if pending.Status != "committing" || len(pending.Output) != 0 || pending.Error.Code != "transaction_pending" {
		t.Fatal("ambiguous commit exposed as terminal")
	}
	// A restart and an expired computation deadline must preserve committing.
	s.mu.Lock()
	record := s.records["tenant:user:write"]
	record.DeadlineAt = time.Now().Add(-time.Hour)
	s.records["tenant:user:write"] = record
	s.mu.Unlock()
	setDataHandler(f, s, r, client)
	got := invocation(t, request(f.h, "GET", "/execution/invocations/"+pending.ID, "", ""), 200)
	if got.Status != "succeeded" || got.Transaction == nil || !got.Transaction.Committed || string(got.Output["fn-out"]) != `"1.00"` || r.calls.Load() != 1 || calls != 2 {
		t.Fatal("recovery did not use original plan")
	}
}

func TestDataWriteReferencePlanPersistsAndRecoversOriginalIntent(t *testing.T) {
	f, s, r := dataFixture()
	f.fn.Function.DataWrite = append(f.fn.Function.DataWrite, c.DataWriteCapability{LinkID: "link", Operations: []string{"create", "delete"}})
	r.result.Operations = append(r.result.Operations, c.TransactionOperation{SchemaID: "schema", Operation: "create", ClientKey: "detail", ValueRefs: map[string]c.TransactionResultReference{"parent-field": {ClientKey: "a"}}})
	r.result.Links = []c.TransactionLinkCreate{{LinkID: "link", ClientKey: "edge", Source: c.TransactionEndpoint{ClientKey: "a"}, Target: c.TransactionEndpoint{ClientKey: "detail"}}}
	r.result.LinkDeletes = []c.TransactionLinkDelete{{LinkID: "link", ClientKey: "old-edge", ID: c.NewID(), IfMatch: `"old-edge-etag"`}}
	expected := digest(r.result.Operations)
	links, deletes := digest(r.result.Links), digest(r.result.LinkDeletes)
	calls := 0
	client := dataClientFunc(func(ctx context.Context, body c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
		calls++
		stored, err := s.FindID(ctx, "tenant", "user", body.InvocationID)
		if err != nil || stored.Transaction == nil || digest(stored.Transaction.Operations) != expected ||
			digest(body.Transaction.Operations) != expected || digest(body.Transaction.Links) != links ||
			digest(body.Transaction.LinkDeletes) != deletes || digest(stored.Transaction.Links) != links ||
			digest(stored.Transaction.LinkDeletes) != deletes {
			t.Fatal("reference plan was lost or changed before persistence/delivery")
		}
		if calls == 1 {
			return c.WriteTransactionResult{}, errors.New("response lost")
		}
		if !body.Lookup {
			t.Fatal("status recovery retried writes")
		}
		return c.WriteTransactionResult{Atomic: true, Committed: true, Status: "committed", Replayed: true}, nil
	})
	setDataHandler(f, s, r, client)
	pending := invocation(t, request(f.h, "POST", "/execution/invocations", "reference-write", validBody), 202)
	if pending.Status != "committing" || len(pending.Output) != 0 {
		t.Fatal("unknown reference commit exposed output")
	}
	// After restart the saved logical references, not a newly run plan, survive.
	r.result = c.ScriptExecutionResult{}
	setDataHandler(f, s, r, client)
	got := invocation(t, request(f.h, "GET", "/execution/invocations/"+pending.ID, "", ""), 200)
	if got.Status != "succeeded" || got.Transaction == nil || got.Transaction.OperationCount != 4 || r.calls.Load() != 1 || calls != 2 {
		t.Fatal("reference recovery reran script or lost operation count")
	}
}

func TestDataWriteMissingReceiptOnlyPostResumesAndFinishFailureRecovers(t *testing.T) {
	f, s, r := dataFixture()
	writes, lookups := 0, 0
	committed := false
	client := dataClientFunc(func(_ context.Context, b c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
		if b.Lookup {
			lookups++
			if !committed {
				return c.WriteTransactionResult{Atomic: true, Status: "not_found"}, nil
			}
		} else {
			writes++
			if writes == 1 {
				return c.WriteTransactionResult{}, errors.New("request lost before commit")
			}
			committed = true
		}
		return c.WriteTransactionResult{Atomic: true, Committed: true, Status: "committed"}, nil
	})
	setDataHandler(f, s, r, client)
	pending := invocation(t, request(f.h, "POST", "/execution/invocations", "resume", validBody), 202)
	got := invocation(t, request(f.h, "GET", "/execution/invocations/"+pending.ID, "", ""), 202)
	if got.Status != "committing" || writes != 1 || lookups != 1 {
		t.Fatal("missing receipt claimed rollback or GET wrote")
	}
	s.failFinish = true
	if w := request(f.h, "POST", "/execution/invocations", "resume", validBody); w.Code != 500 {
		t.Fatal("fixture did not fail terminal persistence")
	}
	s.failFinish = false
	got = invocation(t, request(f.h, "GET", "/execution/invocations/"+pending.ID, "", ""), 200)
	if got.Status != "succeeded" || r.calls.Load() != 1 || writes != 2 {
		t.Fatal("terminal persistence recovery reran script or writes")
	}
}

func TestDataWriteValidationAndRunnerFailureNeverCommit(t *testing.T) {
	for _, kind := range []string{"runtime", "output", "scope", "prepare"} {
		t.Run(kind, func(t *testing.T) {
			f, s, r := dataFixture()
			calls := 0
			switch kind {
			case "runtime":
				r.err = errors.New("code failed")
			case "output":
				r.result.Output = map[string]json.RawMessage{}
			case "scope":
				r.result.Operations[0].SchemaID = "undeclared"
			case "prepare":
				s.failPrepare = true
			}
			setDataHandler(f, s, r, dataClientFunc(func(context.Context, c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
				calls++
				return c.WriteTransactionResult{}, nil
			}))
			w := request(f.h, "POST", "/execution/invocations", "reject", validBody)
			if calls != 0 {
				t.Fatal("invalid execution committed")
			}
			if kind == "prepare" {
				if w.Code != 500 {
					t.Fatal(w.Code)
				}
			} else {
				got := invocation(t, w, 201)
				if got.Status != "failed" || len(got.Output) != 0 {
					t.Fatal("invalid execution succeeded")
				}
			}
		})
	}
}

func TestDataWriteDurableFailureAndAccessRecheck(t *testing.T) {
	f, s, r := dataFixture()
	calls := 0
	setDataHandler(f, s, r, dataClientFunc(func(context.Context, c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
		calls++
		return c.WriteTransactionResult{Atomic: true, Status: "failed", Error: &c.Error{Code: "precondition_failed", Message: "全部回滚"}}, nil
	}))
	got := invocation(t, request(f.h, "POST", "/execution/invocations", "rollback", validBody), 201)
	if got.Status != "failed" || got.Transaction == nil || got.Transaction.Committed || got.Error.Code != "precondition_failed" {
		t.Fatal("durable rollback not delivered")
	}
	f.auth.deny("function.invoke", f.fn.ID)
	if w := request(f.h, "GET", "/execution/invocations/"+got.ID, "", ""); w.Code != 403 || calls != 1 {
		t.Fatal("current invoke denial bypassed")
	}
}

func TestDataWriteRejectsDraftAndExternalConnection(t *testing.T) {
	f, s, r := dataFixture()
	f.meta.setDraft(f.fn)
	setDataHandler(f, s, r, dataClientFunc(func(context.Context, c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
		t.Fatal("unexpected commit")
		return c.WriteTransactionResult{}, nil
	}))
	draft := strings.TrimSuffix(validBody, "}") + `,"draftEtag":"` + digest(f.fn) + `"}`
	if w := request(f.h, "POST", "/execution/invocations", "draft", draft); w.Code != 422 {
		t.Fatal(w.Code)
	}
	if w := externalInvocationRequest(f.h, "POST", "/execution/invocations", "external", validBody); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if r.calls.Load() != 0 {
		t.Fatal("disallowed invocation ran")
	}
}

func TestRemoteDataTransactionsNeverFollowsRedirectWithSession(t *testing.T) {
	leak := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("redirect leaked internal request") }))
	defer leak.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, leak.URL, 307) }))
	defer server.Close()
	client := &RemoteDataTransactions{URL: server.URL, ServiceToken: strings.Repeat("k", 48)}
	if _, err := client.Execute(context.Background(), c.ExecutionTransactionRequest{}); err == nil {
		t.Fatal("redirect accepted as receipt")
	}
}

func TestIncompleteTransactionReceiptKeepsOriginalInvocationPending(t *testing.T) {
	replies := []string{
		`{"atomic":true,"status":"failed"}`,
		`{"atomic":true,"status":"failed","committed":null}`,
		`{"atomic":true,"status":"failed","committed":true}`,
		`{"atomic":true,"status":"committed","committed":true,"error":{"code":"conflict"}}`,
		`{"atomic":true,"status":"committed","committed":true,"results":[]}`,
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var plan c.ExecutionTransactionRequest
		i := int(requests.Add(1)) - 1
		if json.NewDecoder(req.Body).Decode(&plan) != nil || i >= len(replies) {
			t.Error("unexpected transaction request")
			w.WriteHeader(400)
			return
		}
		if plan.Lookup != (i > 0) {
			t.Error("recovery read resubmitted the write")
		}
		_, _ = w.Write([]byte(replies[i]))
	}))
	defer server.Close()
	f, store, runner := dataFixture()
	setDataHandler(f, store, runner, &RemoteDataTransactions{URL: server.URL, ServiceToken: strings.Repeat("k", 48)})
	key := "incomplete-receipt"
	first := invocation(t, request(f.h, "POST", "/execution/invocations", key, validBody), 202)
	path := "/execution/invocations/" + first.ID
	for range replies[1 : len(replies)-1] {
		got := invocation(t, request(f.h, "GET", path, "", ""), 202)
		if got.Status != "committing" || got.ID != first.ID || len(got.Output) != 0 {
			t.Fatal("an incomplete receipt delivered a terminal result")
		}
	}
	got := invocation(t, request(f.h, "GET", path, "", ""), 200)
	replay := invocation(t, request(f.h, "POST", "/execution/invocations", key, validBody), 200)
	if got.ID != first.ID || replay.ID != first.ID || got.Status != "succeeded" || got.Transaction == nil ||
		!got.Transaction.Committed || runner.calls.Load() != 1 {
		t.Fatal("a corrected receipt did not recover the original invocation once")
	}
}

func TestUnknownWriteDefinitionChangeNeverSuggestsANewRequestKey(t *testing.T) {
	f, s, r := dataFixture()
	setDataHandler(f, s, r, dataClientFunc(func(context.Context, c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
		return c.WriteTransactionResult{}, errors.New("unknown commit")
	}))
	pending := invocation(t, request(f.h, "POST", "/execution/invocations", "unknown", validBody), 202)
	f.fn.Function.Runtime.Source = "def main(inputs,ctx): return {}"
	f.meta.set(f.fn)
	w := request(f.h, "GET", "/execution/invocations/"+pending.ID, "", "")
	if w.Code != 409 {
		t.Fatal(w.Code)
	}
	var failure c.Error
	_ = json.Unmarshal(w.Body.Bytes(), &failure)
	if failure.Code != "definition_changed" || !strings.Contains(failure.Message, "请勿更换请求标识") {
		t.Fatal("unknown transaction suggested repeating effects")
	}
	stored, _ := s.FindID(context.Background(), "tenant", "user", pending.ID)
	if stored.Invocation.Status != "committing" || r.calls.Load() != 1 {
		t.Fatal("definition change altered unknown commit")
	}
}

func TestDataWriteRequiresConfiguredDataEndpointBeforeRunningCode(t *testing.T) {
	for _, endpoint := range []string{"", "ftp://data.test", "http://user:secret@data.test", "http://data.test?query=1"} {
		f, s, r := dataFixture()
		setDataHandler(f, s, r, &RemoteDataTransactions{URL: endpoint, ServiceToken: strings.Repeat("k", 48)})
		var caps struct {
			DataWriteTransactions bool `json:"dataWriteTransactions"`
		}
		w := request(f.h, "GET", "/execution/capabilities", "", "")
		if json.Unmarshal(w.Body.Bytes(), &caps) != nil || caps.DataWriteTransactions {
			t.Fatal("unconfigured data endpoint advertised")
		}
		if got := request(f.h, "POST", "/execution/invocations", "bad-endpoint", validBody); got.Code != 503 || r.calls.Load() != 0 {
			t.Fatal("unconfigured data endpoint executed code")
		}
	}
}
