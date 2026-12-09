package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/execution"
)

// Hold one real impact receipt while Metadata still owns the definition lock.
type draftImpactTransport struct {
	http.RoundTripper
	target          atomic.Pointer[string]
	checked, resume chan struct{}
}

func (s *draftImpactTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := s.RoundTripper.RoundTrip(r)
	target := s.target.Load()
	if err == nil && target != nil && r.URL.Path == *target && resp.StatusCode == 200 && s.target.CompareAndSwap(target, nil) {
		close(s.checked)
		select {
		case <-s.resume:
		case <-r.Context().Done():
			resp.Body.Close()
			return nil, r.Context().Err()
		}
	}
	return resp, err
}

func recoverExpiredInvocation(t *testing.T, ctx context.Context, store *execution.SQLStore, execConfig execution.Config, orphan execution.Record) {
	t.Helper()
	// Advance the persisted worker deadline, avoiding a real 100-second wait.
	if _, err := store.DB.ExecContext(ctx, "UPDATE af_execution_invocations SET deadline_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE tenant_id=? AND id=?", orphan.TenantID, orphan.Invocation.ID); err != nil {
		t.Fatal(err)
	}
	workerCtx, stopWorker := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- execution.RunWorker(workerCtx, execConfig) }()
	defer func() {
		stopWorker()
		if err := <-stopped; err != nil {
			t.Errorf("recovery worker: %v", err)
		}
	}()
	for deadline := time.Now().Add(5 * time.Second); ; {
		found, err := store.FindKey(ctx, orphan.TenantID, orphan.SubjectID, orphan.RequestKey)
		if err == nil && found.Invocation.Status == "interrupted" && found.Invocation.ID == orphan.Invocation.ID && found.Invocation.Output == nil {
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatal("worker did not persist the interruption of the original invocation")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func verifyDraftExecutionDeletion(t *testing.T, ctx context.Context, client *publicSecurityHTTP, store *execution.SQLStore, runner lifecycleFixtureRunner,
	impact *draftImpactTransport, execConfig execution.Config, tenant, subject, category, group, metaURL, execURL string) {
	t.Helper()
	trialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	start := func(method, path string, body any, headers map[string]string) <-chan int {
		t.Helper()
		var raw []byte
		if body != nil {
			var err error
			if raw, err = json.Marshal(body); err != nil {
				t.Fatal(err)
			}
		}
		req := client.newRequest(method, path, bytes.NewReader(raw), headers).WithContext(trialCtx)
		done := make(chan int, 1)
		go func() {
			res, err := client.client.Do(req)
			if err != nil {
				done <- 0
				return
			}
			res.Body.Close()
			done <- res.StatusCode
		}()
		return done
	}
	expectStatus := func(done <-chan int, want int) {
		t.Helper()
		select {
		case status := <-done:
			if status != want {
				t.Fatalf("draft lifecycle HTTP %d, want %d", status, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("draft lifecycle request did not finish")
		}
	}
	definitions := metaURL + "/metadata/definitions"
	create := func(kind c.Kind, name string) c.CurrentDefinition {
		t.Helper()
		d := c.Definition{Kind: kind, Name: name, CategoryID: category, GroupID: group}
		body := &c.Callable{SideEffects: "none", Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 10, Source: "def main(inputs):\n    return {}\n"}}
		if kind == c.KindAction {
			d.Action = body
		} else {
			d.Function = body
		}
		var draft c.CurrentDefinition
		client.request("POST", definitions, d, nil, 201, &draft)
		return draft
	}
	etag := func(draft c.CurrentDefinition) map[string]string {
		return map[string]string{"If-Match": `"` + draft.ETag + `"`}
	}
	trial := func(draft c.CurrentDefinition, key string) <-chan int {
		return start("POST", execURL+"/execution/invocations", c.InvocationRequest{DefinitionID: draft.Definition.ID, DraftETag: draft.ETag,
			Input: map[string]json.RawMessage{}}, map[string]string{"Idempotency-Key": key})
	}
	for _, kind := range []c.Kind{c.KindAction, c.KindFunction} {
		draft := create(kind, "草稿删除试运行 "+string(kind))
		path := definitions + "/" + draft.Definition.ID
		client.request("GET", path+"/delete-preview", nil, etag(draft), 204, nil)
		done := trial(draft, c.NewID())
		select {
		case <-runner.started:
		case status := <-done:
			t.Fatalf("draft invocation returned %d before entering the runner", status)
		case <-time.After(5 * time.Second):
			t.Fatal("draft invocation did not reach the runner")
		}
		wantStatus := 201
		if kind == c.KindAction {
			// The pending invocation belongs to this ID even after a draft edit.
			candidate := draft.Definition
			candidate.Description = "试运行期间保存"
			client.request("PUT", path+"/draft", candidate, etag(draft), 200, &draft)
			wantStatus = 409
		}
		for _, op := range []struct{ method, suffix string }{{"GET", "/delete-preview"}, {"DELETE", ""}} {
			var failure c.Error
			client.request(op.method, path+op.suffix, nil, etag(draft), 409, &failure)
			if failure.Code != "definition_execution_in_use" {
				t.Fatalf("unexpected draft deletion blocker %s", failure.Code)
			}
		}
		select {
		case runner.release <- struct{}{}:
		case <-time.After(5 * time.Second):
			t.Fatal("draft invocation did not accept runner release")
		}
		expectStatus(done, wantStatus)
		client.request("DELETE", path, nil, etag(draft), 204, nil)
	}

	// An unpublished pure trial may outlive the first publication under a
	// different side-effect declaration. Both snapshots share the same ID.
	changed := create(c.KindAction, "试运行期间发布外部写入声明")
	priorTrial := trial(changed, c.NewID())
	select {
	case <-runner.started:
	case status := <-priorTrial:
		t.Fatalf("trial returned %d before declaration publication", status)
	case <-time.After(5 * time.Second):
		t.Fatal("trial did not reach runner before declaration publication")
	}
	changedPath := definitions + "/" + changed.Definition.ID
	declaration := changed.Definition
	declaration.Action = &c.Callable{SideEffects: "externalWrite"}
	client.request("PUT", changedPath+"/draft", declaration, etag(changed), 200, &changed)
	client.request("POST", changedPath+"/publish", nil, etag(changed), 200, nil)
	client.request("GET", changedPath, nil, nil, 200, &changed)
	for _, op := range []struct{ method, suffix string }{{"GET", "/disable-preview"}, {"POST", "/disable"}} {
		var blocked c.Error
		client.request(op.method, changedPath+op.suffix, nil, etag(changed), 409, &blocked)
		if blocked.Code != "definition_execution_in_use" {
			t.Fatalf("unexpected earlier trial blocker: %s", blocked.Code)
		}
	}
	select {
	case runner.release <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatal("earlier trial did not accept runner release")
	}
	expectStatus(priorTrial, 404)
	client.request("POST", changedPath+"/disable", nil, etag(changed), 200, nil)
	client.request("DELETE", changedPath, nil, etag(changed), 204, nil)

	draft := create(c.KindAction, "中断试运行的草稿")
	draftPath := definitions + "/" + draft.Definition.ID
	lost := trial(draft, lostDraftFinishKey)
	select {
	case <-runner.started:
	case status := <-lost:
		t.Fatalf("draft returned %d before simulating API loss", status)
	case <-time.After(5 * time.Second):
		t.Fatal("draft did not reach the runner before simulated API loss")
	}
	select {
	case runner.release <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatal("draft did not finish computation before simulated API loss")
	}
	expectStatus(lost, 500)
	orphan, err := store.FindKey(ctx, tenant, subject, lostDraftFinishKey)
	if err != nil || orphan.Invocation.Status != "running" {
		t.Fatal("failed persistence did not leave a running trial")
	}
	edited := draft.Definition
	edited.Description = "试运行中断后保存"
	client.request("PUT", draftPath+"/draft", edited, etag(draft), 200, &draft)
	resultPath := execURL + "/execution/invocations/" + orphan.Invocation.ID
	client.request("GET", resultPath, nil, nil, 409, nil)
	client.request("DELETE", draftPath, nil, etag(draft), 409, nil)
	recoverExpiredInvocation(t, ctx, store, execConfig, orphan)
	client.request("GET", resultPath, nil, nil, 409, nil)
	client.request("GET", draftPath+"/delete-preview", nil, etag(draft), 204, nil)
	client.request("DELETE", draftPath, nil, etag(draft), 204, nil)
	select {
	case <-runner.started:
		t.Fatal("draft recovery reran the computation")
	default:
	}

	draft = create(c.KindFunction, "删除期间到达的试运行")
	path := definitions + "/" + draft.Definition.ID
	target := "/internal/definitions/" + draft.Definition.ID + "/execution-impact"
	impact.target.Store(&target)
	deletion := start("DELETE", path, nil, etag(draft))
	release := sync.OnceFunc(func() { close(impact.resume) })
	defer release()
	select {
	case <-impact.checked:
	case status := <-deletion:
		t.Fatalf("deletion returned %d before the execution check", status)
	case <-time.After(5 * time.Second):
		t.Fatal("deletion did not reach Execution")
	}
	key := c.NewID()
	done := trial(draft, key)
	for deadline := time.Now().Add(3 * time.Second); ; {
		record, err := store.FindKey(ctx, tenant, subject, key)
		if err == nil && record.Invocation.Status == "running" {
			break
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) || time.Now().After(deadline) {
			t.Fatal("late draft invocation did not persist its claim")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-runner.started:
		t.Fatal("draft invocation entered the runner while deletion held the definition lock")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	expectStatus(deletion, 204)
	expectStatus(done, 404)
	record, err := store.FindKey(ctx, tenant, subject, key)
	if err != nil || record.Invocation.Status != "failed" || record.Invocation.Error == nil || record.Invocation.Error.Code != "authorization_changed" {
		t.Fatal("late draft invocation did not persist its terminal outcome")
	}
	select {
	case <-runner.started:
		t.Fatal("deleted draft entered the runner")
	default:
	}
}
