package execution

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestJobReadsAuthorizedSnapshotWithoutPersistingIt(t *testing.T) {
	f := newFixture()
	action := f.fn
	action.Kind, action.ID, action.Action, action.Function = c.KindAction, "read-action", action.Function, nil
	action.Action.Input = []c.Property{{ID: "anchor", Name: "对象", DataType: "uuid", Required: true}}
	action.Action.TargetSchemaIDs = []string{"schema"}
	action.Action.RecordRead = &c.ActionRecordRead{SchemaID: "schema", InstanceInputID: "anchor", FieldIDs: []string{"field"}}
	f.meta.set(action)
	snapshot := c.ActionRecordSnapshot{ETag: "etag", Values: map[string]json.RawMessage{"field": json.RawMessage(`"transient"`)}}
	client := recordReadFixture{read: func(req c.ActionRecordReadRequest) (c.ActionRecordSnapshot, error) {
		if req.Session.Token != "" || req.Session.SessionFingerprint != "original-session" || req.Session.Method != "GET" {
			t.Fatal("worker did not use the original session fingerprint")
		}
		return snapshot, nil
	}}
	worker := handler{cfg: Config{Authorizer: f.auth, SessionChecker: f.auth, Metadata: f.meta, Runner: f.runner, DataTransactions: client}}
	f.runner.run = func(_ context.Context, _ *c.ScriptRuntime, input map[string]json.RawMessage, _ string) (map[string]json.RawMessage, error) {
		if string(input[c.ActionRecordInputName]) != `{"field":"transient"}` {
			t.Fatal("record was not injected")
		}
		return map[string]json.RawMessage{"结果": json.RawMessage(`"1.00"`)}, nil
	}
	record := Record{TenantID: "tenant", SubjectID: "user", Root: action, Implementation: action,
		Input:            map[string]json.RawMessage{"对象": json.RawMessage(`"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"`)},
		RecordReadDigest: actionRecordDigest(snapshot),
		Job:              &jobAdmission{ExpiresAt: time.Now().Add(time.Minute), SessionFingerprint: "original-session"},
		Invocation:       c.Invocation{ID: c.NewID(), Status: "running", Attempt: 1},
	}
	changed := record
	changed.RecordReadDigest = "stale"
	worker.computeJob(context.Background(), &changed)
	if changed.Invocation.Status != "failed" || f.runner.calls.Load() != 0 {
		t.Fatal("changed record was executed")
	}
	worker.computeJob(context.Background(), &record)
	if record.Invocation.Status != "succeeded" || record.Input[c.ActionRecordInputName] != nil {
		t.Fatalf("unexpected job status or persisted input: %s", record.Invocation.Status)
	}
}

func TestJobReadWritePlanUsesOriginalSnapshotGuard(t *testing.T) {
	f, _, runner := dataFixture()
	action := f.fn
	action.Kind, action.ID, action.Action, action.Function = c.KindAction, "read-write-action", action.Function, nil
	action.Action.Input = []c.Property{{ID: "anchor", Name: "对象", DataType: "uuid", Required: true}}
	action.Action.TargetSchemaIDs = []string{"schema"}
	action.Action.DataWrite[0].Operations = []string{"update"}
	action.Action.RecordRead = &c.ActionRecordRead{SchemaID: "schema", InstanceInputID: "anchor", FieldIDs: []string{"field"}}
	f.meta.set(action)
	const id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	snapshot := c.ActionRecordSnapshot{ETag: "original", Authorization: "authority", Values: map[string]json.RawMessage{"field": json.RawMessage(`"before"`)}}
	client := recordReadFixture{read: func(c.ActionRecordReadRequest) (c.ActionRecordSnapshot, error) { return snapshot, nil }}
	worker := handler{cfg: Config{Authorizer: f.auth, SessionChecker: f.auth, Metadata: f.meta, Runner: runner, DataTransactions: client},
		jobs: &SQLStore{}}
	record := Record{TenantID: "tenant", SubjectID: "user", Root: action, Implementation: action,
		Input:            map[string]json.RawMessage{"对象": json.RawMessage(`"` + id + `"`)},
		RecordReadDigest: actionRecordDigest(snapshot), Job: &jobAdmission{ExpiresAt: time.Now().Add(time.Minute)},
		Invocation: c.Invocation{ID: c.NewID(), Status: "running", Attempt: 1},
	}
	runner.result.Operations[0].Operation = "update"
	runner.checkInput = func(input map[string]json.RawMessage) {
		if string(input[c.ActionRecordInputName]) != `{"field":"before"}` {
			t.Fatal("guarded update runner did not receive the authorized snapshot")
		}
	}
	runner.result.Operations[0].ID = c.NewID()
	rejected := record
	worker.computeJob(context.Background(), &rejected)
	if rejected.Invocation.Status != "failed" || rejected.Transaction != nil {
		t.Fatal("worker accepted an update of another record")
	}
	runner.result.Operations[0].ID = id
	runner.result.Operations[0].IfMatch = `"runner-supplied"`
	worker.computeJob(context.Background(), &record)
	if record.Invocation.Status != "committing" || record.Transaction == nil ||
		record.Transaction.Operations[0].IfMatch != `"original"` || record.RecordReadAuthorization != "authority" ||
		record.Input[c.ActionRecordInputName] != nil {
		t.Fatalf("unexpected status or guard: %s", record.Invocation.Status)
	}
}

func TestAsyncLinkPlanPreservesReferencesAndChecksBothDeclarations(t *testing.T) {
	f, _, runner := dataFixture()
	function := f.fn
	function.Function.DataWrite = append(function.Function.DataWrite, c.DataWriteCapability{LinkID: "link", Operations: []string{"create", "delete"}})
	action := c.Definition{Kind: c.KindAction, Action: &c.Callable{SideEffects: "dataWrite", DataWrite: function.Function.DataWrite}}
	result := runner.result
	result.Links = []c.TransactionLinkCreate{{LinkID: "link", ClientKey: "edge", Source: c.TransactionEndpoint{ClientKey: result.Operations[0].ClientKey}, Target: c.TransactionEndpoint{ID: c.NewID()}}}
	result.LinkDeletes = []c.TransactionLinkDelete{{LinkID: "link", ClientKey: "old", ID: c.NewID(), IfMatch: `"original"`}}
	record := Record{Root: action, Implementation: function, Invocation: c.Invocation{ID: c.NewID()}}
	if !asyncWriteAction(action, function) {
		t.Fatal("declared link transaction cannot be queued")
	}
	if err := prepareJobPlan(&record, result); err != nil {
		t.Fatal(err)
	}
	if record.Invocation.Status != "committing" || record.Invocation.Transaction.OperationCount != 3 ||
		digest(record.Transaction.Links) != digest(result.Links) || digest(record.Transaction.LinkDeletes) != digest(result.LinkDeletes) {
		t.Fatal("prepared job lost its relation operations")
	}
	withValues := result
	withValues.Links = append([]c.TransactionLinkCreate(nil), result.Links...)
	withValues.Links[0].Values = map[string]json.RawMessage{c.NewID(): json.RawMessage(`false`)}
	forbidden := Record{Root: action, Implementation: function}
	if err := prepareJobPlan(&forbidden, withValues); err == nil || forbidden.Transaction != nil {
		t.Fatal("runner gained undeclared Link property writes")
	}
	for _, dropRoot := range []bool{false, true} {
		rejected := Record{Root: action, Implementation: function}
		if dropRoot {
			call := *rejected.Root.Action
			call.DataWrite = call.DataWrite[:1]
			rejected.Root.Action = &call
		} else {
			call := *rejected.Implementation.Function
			call.DataWrite = call.DataWrite[:1]
			rejected.Implementation.Function = &call
		}
		if err := prepareJobPlan(&rejected, result); err == nil || rejected.Transaction != nil {
			t.Fatal("relation write accepted without a declaration on both definitions")
		}
	}
}

type jobReadinessRunner struct {
	*fakeRunner
	onReady func()
}

func (r jobReadinessRunner) Ready(ctx context.Context) (string, error) {
	r.onReady()
	return r.fakeRunner.Ready(ctx)
}

func TestJobDoesNotStartAfterDefinitionDeletion(t *testing.T) {
	for _, duringReadiness := range []bool{false, true} {
		name := "before_worker_claim"
		if duringReadiness {
			name = "during_runtime_readiness"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			deleteDefinition := func() {
				f.meta.mu.Lock()
				defer f.meta.mu.Unlock()
				delete(f.meta.definitions, "tenant:function")
			}
			runner := jobReadinessRunner{fakeRunner: f.runner, onReady: deleteDefinition}
			worker := handler{cfg: Config{Authorizer: f.auth, SessionChecker: f.auth, Metadata: f.meta, Runner: runner}}
			record := Record{
				TenantID: "tenant", SubjectID: "user", Root: f.fn, Implementation: f.fn,
				Job:        &jobAdmission{ExpiresAt: time.Now().Add(time.Minute)},
				Invocation: c.Invocation{ID: c.NewID(), Status: "running", Attempt: 1},
			}
			if !duringReadiness {
				deleteDefinition()
			}
			worker.computeJob(context.Background(), &record)
			if f.runner.calls.Load() != 0 {
				t.Fatal("worker ran the deleted definition")
			}
			if record.Invocation.Status != "failed" || record.Invocation.Error == nil || record.Invocation.Error.Code != "authorization_or_definition_changed" {
				t.Fatalf("expected terminal authorization failure, got %s (%v)", record.Invocation.Status, record.Invocation.Error)
			}
		})
	}
}
