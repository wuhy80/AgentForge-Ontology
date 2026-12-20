package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	data "github.com/wuhy80/AgentForge-Ontology/services/data"
	"github.com/wuhy80/AgentForge-Ontology/services/execution"
)

// Wait for both loops before taking a snapshot or closing either database.
func startBackupWorkers(t *testing.T, ctx context.Context, dataConfig data.Config, jobs *execution.Config) func() {
	t.Helper()
	workers, cancel := context.WithCancel(ctx)
	var group sync.WaitGroup
	group.Go(func() { data.RunLifecycleComputeWorker(workers, dataConfig) })
	if jobs != nil {
		group.Go(func() {
			if err := execution.RunWorker(workers, *jobs); err != nil {
				t.Error("backup execution worker stopped with an error")
			}
		})
	}
	return sync.OnceFunc(func() {
		cancel()
		stopped := make(chan struct{})
		go func() { group.Wait(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(30 * time.Second):
			t.Fatal("backup workers did not stop before the snapshot deadline")
		}
	})
}

// Interrupt the Data worker after the real TLS response, before it can
// acknowledge the queued invocation in the outbox.
type backupComputeReceipt struct {
	base     http.RoundTripper
	accepted chan struct{}
}

func (r *backupComputeReceipt) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	if err != nil || req.URL.Path != "/internal/lifecycle-computations" || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	resp.Body.Close()
	select {
	case r.accepted <- struct{}{}:
	case <-req.Context().Done():
	}
	<-req.Context().Done()
	return nil, req.Context().Err()
}

type backupComputation struct {
	path, run, value string
}

type backupComputations struct {
	completed, unconfirmed, pending, revoked backupComputation
	output, field                            string
	result                                   c.Invocation
}

func (item backupComputation) checkCount(t *testing.T, ctx context.Context, b *backupServices, tenant string, want int) {
	t.Helper()
	var count int
	err := b.engines[2].DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM af_execution_invocations WHERE tenant_id=? AND request_key=?", tenant, "lifecycle/"+item.run).Scan(&count)
	if err != nil || count != want {
		t.Fatalf("stage task count %d, want %d", count, want)
	}
}

func (item backupComputation) checkStage(t *testing.T, b *backupServices, user *executionHTTP, want string) c.LifecycleRun {
	t.Helper()
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); {
		var view c.RecordLifecycle
		_, status := user.requestStatus("GET", b.data.URL+item.path+"/lifecycle", nil, nil, &view, 200, 429)
		if status == 429 {
			time.Sleep(time.Second)
			continue
		}
		if len(view.History) != 1 || view.History[0].Compute == nil {
			t.Fatal("expected exactly one stage event with a computation")
		}
		run := view.History[0]
		if run.ID == "" || run.To != view.StageID || (item.run != "" && item.run != run.ID) {
			t.Fatal("stage event identity changed")
		}
		if run.Compute.Status == want {
			if (want == "pending" && run.Compute.InvocationID != "") || (want == "succeeded" && run.Compute.InvocationID != run.ID) {
				t.Fatal("unexpected delivery identity")
			}
			return run
		}
		if want == "pending" || (run.Compute.Status != "pending" && run.Compute.Status != "queued" && run.Compute.Status != "running") {
			t.Fatalf("unexpected stage status %s, code %s", run.Compute.Status, run.Compute.FailureCode)
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatal("stage event did not reach " + want)
	return c.LifecycleRun{}
}

func (item backupComputation) checkResult(t *testing.T, b *backupServices, user *executionHTTP, output string) c.Invocation {
	t.Helper()
	item.checkStage(t, b, user, "succeeded")
	var job c.Invocation
	user.request("GET", b.execution.URL+"/execution/invocations/"+item.run, nil, nil, 200, &job)
	if job.ID != item.run || job.Status != "succeeded" || job.Attempt != 1 || string(job.Output[output]) != string(raw("已核对"+item.value)) {
		t.Fatal("stage invocation identity, result or attempt differs")
	}
	return job
}

func (cases backupComputations) checkOutstanding(t *testing.T, ctx context.Context, b *backupServices, user *executionHTTP, tenant string) {
	t.Helper()
	cases.completed.checkCount(t, ctx, b, tenant, 1)
	cases.unconfirmed.checkStage(t, b, user, "pending")
	cases.unconfirmed.checkCount(t, ctx, b, tenant, 1)
	var queued c.Invocation
	user.request("GET", b.execution.URL+"/execution/invocations/"+cases.unconfirmed.run, nil, nil, 202, &queued)
	if queued.ID != cases.unconfirmed.run || queued.Status != "queued" || queued.Attempt != 0 {
		t.Fatal("unconfirmed stage task was not preserved unclaimed")
	}
	cases.pending.checkStage(t, b, user, "pending")
	cases.pending.checkCount(t, ctx, b, tenant, 0)
	cases.revoked.checkStage(t, b, user, "pending")
	cases.revoked.checkCount(t, ctx, b, tenant, 0)
}

func freezeBackupComputations(t *testing.T, ctx context.Context, b *backupServices, admin, revoked *executionHTTP, tenant string, publish func(c.Definition) c.CurrentDefinition) backupComputations {
	t.Helper()
	fn := publish(c.Definition{Kind: c.KindFunction, Name: "备份阶段计算", Function: &c.Callable{
		SideEffects: "none", Input: []c.Property{{Name: "输入", DataType: "string", Required: true}}, Output: []c.Property{{Name: "输出", DataType: "string", Required: true}},
		Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 10, Source: "def main(inputs):\n    return {'输出': '已核对' + inputs['输入']}\n"},
	}})
	field, initial, done, move := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "还原阶段计算记录", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: field, Name: "标题", DataType: "string", Required: true}},
		Lifecycle: &c.SchemaLifecycle{InitialStageID: initial, Stages: []c.LifecycleStage{
			{ID: initial, Name: "待核对"},
			{ID: done, Name: "已核对", ComputeFunctionID: fn.Definition.ID, ComputeInputs: map[string]string{fn.Definition.Function.Input[0].ID: field}},
		}, Transitions: []c.LifecycleTransition{{ID: move, Name: "核对", From: initial, To: done}}},
	}})
	create := func(submitter *executionHTTP, value string) backupComputation {
		t.Helper()
		path := "/data/schemas/" + model.Definition.ID + "/instances"
		var row c.Instance
		admin.request("POST", b.data.URL+path, c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw(value)}}, nil, 201, &row)
		item := backupComputation{path: path + "/" + row.ID, value: value}
		submitter.request("POST", b.data.URL+item.path+"/lifecycle/transitions", map[string]string{"transitionId": move}, nil, 204, nil)
		item.run = item.checkStage(t, b, admin, "pending").ID
		return item
	}
	cases := backupComputations{field: field, output: fn.Definition.Function.Output[0].ID, completed: create(admin, "甲")}
	finish := startBackupWorkers(t, ctx, b.dataConfig, &b.executionConfig)
	defer finish()
	cases.result = cases.completed.checkResult(t, b, admin, cases.output)
	finish()

	cases.unconfirmed = create(admin, "乙")
	gate := &backupComputeReceipt{base: b.transport, accepted: make(chan struct{})}
	cfg := b.dataConfig
	cfg.HTTPClient = &http.Client{Transport: gate, Timeout: b.client.Timeout, CheckRedirect: b.client.CheckRedirect}
	stop := startBackupWorkers(t, ctx, cfg, nil)
	defer stop()
	select {
	case <-gate.accepted:
		stop()
	case <-time.After(15 * time.Second):
		t.Fatal("stage delivery was never accepted by Execution")
	}
	cases.pending = create(admin, "丙")
	cases.revoked = create(revoked, "丁")
	cases.checkOutstanding(t, ctx, b, admin, tenant)
	if b.runner.pureCalls.Load() != 1 {
		t.Fatal("unexpected pre-backup stage executions")
	}
	return cases
}

func (cases backupComputations) verifyRestored(t *testing.T, ctx context.Context, b *backupServices, user, reader, foreign *executionHTTP, tenant string) {
	t.Helper()
	cases.checkOutstanding(t, ctx, b, user, tenant)
	if result := cases.completed.checkResult(t, b, user, cases.output); !reflect.DeepEqual(result, cases.result) {
		t.Fatal("restored stage result changed")
	}
	invocation := b.execution.URL + "/execution/invocations/" + cases.completed.run
	reader.request("GET", invocation, nil, nil, 404, nil)
	foreign.request("GET", invocation, nil, nil, 404, nil)
	path := b.data.URL + cases.completed.path
	headers := user.request("GET", path, nil, nil, 200, nil)
	user.request("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{cases.field: raw("已修改")}}, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	var stale struct {
		Code   string
		Output map[string]json.RawMessage
	}
	user.request("GET", invocation, nil, nil, 409, &stale)
	if stale.Code != "lifecycle_record_changed" || len(stale.Output) != 0 || b.runner.pureCalls.Load() != 0 {
		t.Fatal("changed record did not invalidate restored result without rerunning")
	}
}

func (cases backupComputations) verifyDelivered(t *testing.T, ctx context.Context, b *backupServices, user *executionHTTP, tenant string) {
	t.Helper()
	cases.unconfirmed.checkResult(t, b, user, cases.output)
	cases.pending.checkResult(t, b, user, cases.output)
	denied := cases.revoked.checkStage(t, b, user, "failed")
	if denied.Compute.FailureCode != "unauthenticated" || denied.Compute.InvocationID != "" {
		t.Fatal("restored delivery did not enforce the original session")
	}
	cases.revoked.checkCount(t, ctx, b, tenant, 0)
	for _, item := range []backupComputation{cases.completed, cases.unconfirmed, cases.pending} {
		item.checkCount(t, ctx, b, tenant, 1)
	}
	if b.runner.pureCalls.Load() != 2 {
		t.Fatal("restored worker reran completed work or missed a stage computation")
	}
	t.Log("backup_compute_passed completed=1 stale_result=409 queued_without_receipt=1 pending=1 revoked_rejected=1 restored_python_calls=2 stage_jobs=3")
}
