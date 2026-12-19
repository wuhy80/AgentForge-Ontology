package execution

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestJobTimingsOptIn(t *testing.T) {
	f := newFixture()
	cfg := Config{WorkerContext: t.Context(), SessionChecker: f.auth, Runner: f.runner}
	for _, value := range []string{"", "true", "1", "0"} {
		t.Setenv("ONTOLOGY_EXECUTION_JOB_TIMINGS", value)
		if enabled := newExecutionHandler(cfg).jobTimingLog != nil; enabled != (value == "1") {
			t.Fatalf("unexpected timing configuration for %q", value)
		}
	}
	t.Setenv("ONTOLOGY_EXECUTION_JOB_TIMINGS", "1")
	cfg.ExternalWorkers = true
	if newExecutionHandler(cfg).jobTimingLog != nil {
		t.Fatal("API-only handler enabled worker timings")
	}
}

func TestJobTimingsAccumulateOnlyWithinLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &jobTimings{started: time.Now()}
		ctx := context.WithValue(t.Context(), jobTimingKey{}, m)
		for _, delay := range []time.Duration{time.Millisecond, 250 * time.Microsecond} {
			stop := startJobStage(ctx, stageAccess)
			time.Sleep(delay)
			stop()
		}
		startJobStage(t.Context(), stageAccess)()
		noteJobSave(ctx, false, nil, "succeeded")
		var out bytes.Buffer
		m.report(log.New(&out, "", 0), false, 2)
		if got := out.String(); got != "execution job_timing resume=false attempt=2 saved=false succeeded=false total_us=1250 access_us=1250 access_n=2\n" {
			t.Fatalf("incorrect timing line: %q", got)
		}
	})
}

type timingJobStore struct {
	*preparingMemoryStore
	jobStore
}

func (*timingJobStore) jobActive(context.Context, Record) (bool, error) { return true, nil }
func (s *timingJobStore) prepareWriteJob(ctx context.Context, r Record) (bool, error) {
	return s.Prepare(ctx, r)
}
func (s *timingJobStore) finishJob(ctx context.Context, r Record) (bool, error) {
	return s.Finish(ctx, r)
}

func TestJobTimingsWriteRecoveryAndRevocation(t *testing.T) {
	f, store, runner := dataFixture()
	action := f.fn
	action.Kind, action.ID, action.Action, action.Function = c.KindAction, "private-action", action.Function, nil
	f.meta.set(action)
	record := Record{TenantID: "tenant", SubjectID: "user", RequestKey: "private-key", Root: action, Implementation: action,
		Job:        &jobAdmission{SessionFingerprint: "private-session", ExpiresAt: time.Now().Add(time.Minute)},
		Invocation: c.Invocation{ID: "private-job", Attempt: 1, Status: "running", CreatedAt: time.Now().UTC().Format(jobTimeLayout)}}
	if ok, err := store.Claim(t.Context(), record); err != nil || !ok {
		t.Fatal("failed to seed job")
	}
	var out bytes.Buffer
	calls := 0
	data := dataClientFunc(func(_ context.Context, _ c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
		calls++
		if calls == 1 {
			return c.WriteTransactionResult{}, errors.New("private-failure")
		}
		return c.WriteTransactionResult{Committed: true, Status: "committed"}, nil
	})
	cfg := Config{WorkerContext: t.Context(), Store: &timingJobStore{preparingMemoryStore: store}, Runner: runner,
		Authorizer: f.auth, Metadata: f.meta, SessionChecker: f.auth, DataTransactions: data}
	h := newExecutionHandler(cfg)
	h.jobTimingLog = log.New(&out, "", 0)
	check := func(want, absent []string) {
		t.Helper()
		line := out.String()
		out.Reset()
		if strings.Count(line, "\n") != 1 || strings.Contains(line, "private") {
			t.Fatalf("expected one sanitized line: %q", line)
		}
		for _, field := range want {
			if !strings.Contains(line, field) {
				t.Fatalf("missing %s in %s", field, line)
			}
		}
		for _, field := range absent {
			if strings.Contains(line, field) {
				t.Fatalf("unexpected %s in %s", field, line)
			}
		}
	}
	h.runJob(t.Context(), record)
	check([]string{"resume=false", "saved=false succeeded=false", "access_n=4", "ready_n=1", "runner_n=1", "prepare_n=1", "data_n=1"}, []string{"finish_n="})
	prepared, err := store.FindID(t.Context(), "tenant", "user", record.Invocation.ID)
	if err != nil || prepared.Invocation.Status != "committing" {
		t.Fatal("lost response did not retain the pending write")
	}
	h.runJob(t.Context(), prepared)
	check([]string{"resume=true", "saved=true succeeded=true", "access_n=1", "data_n=1", "finish_n=1"}, []string{"ready_n=", "runner_n=", "prepare_n="})
	f.auth.loggedOut.Store(true)
	record.RequestKey, record.Invocation.ID = "private-revoked", "private-other"
	if ok, err := store.Claim(t.Context(), record); err != nil || !ok {
		t.Fatal("failed to seed revoked job")
	}
	h.runJob(t.Context(), record)
	check([]string{"saved=true succeeded=false", "access_n=1", "finish_n=1"}, []string{"ready_n=", "runner_n=", "data_n="})
	if calls != 2 || runner.calls.Load() != 1 {
		t.Fatal("worker reran code or submitted an extra transaction")
	}
}

func TestJobTimingsRunnerStages(t *testing.T) {
	for _, failCleanup := range []bool{false, true} {
		m := &jobTimings{started: time.Now()}
		ctx := context.WithValue(t.Context(), jobTimingKey{}, m)
		runner := &DockerRunner{Isolation: "trusted", command: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			switch args[0] {
			case "ps":
				if failCleanup && strings.Contains(strings.Join(args, " "), "name=^") {
					return helperCommand(ctx, 1, "")
				}
				return helperCommand(ctx, 0, "")
			case "image":
				return helperCommand(ctx, 0, "sha256:"+strings.Repeat("a", 64)+" linux")
			case "create":
				return helperCommand(ctx, 0, "")
			case "start":
				return pythonHelper(ctx, "ready", "{}")
			case "rm":
				if failCleanup {
					return helperCommand(ctx, 1, "")
				}
				return helperCommand(ctx, 0, "")
			default:
				t.Fatalf("unexpected command %q", args[0])
				return nil
			}
		}}
		image, err := runner.Ready(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = runner.Run(ctx, newFixture().fn.Function.Runtime, nil, image)
		var failure *RunError
		if failCleanup {
			if !errors.As(err, &failure) || failure.Code != "cleanup_unconfirmed" || len(runner.pending) != 1 {
				t.Fatalf("cleanup failure was not retained: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		for _, stage := range []jobStage{stageRecovery, stageImage, stageCreate, stageStart, stagePythonAck, stageCleanup} {
			if m.stages[stage].count != 1 {
				t.Fatalf("incorrect count for %s: %+v", jobStageNames[stage], m.stages[stage])
			}
		}
	}
}
