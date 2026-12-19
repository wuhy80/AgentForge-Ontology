package execution

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Neither subprocess may depend on the other's output. Use a rendezvous
// instead of comparing wall clock durations on shared development hosts.
func TestWorkerReadinessParallel(t *testing.T) {
	const id = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name                     string
		cleanupFails, imageFails bool
	}{
		{"success", false, false}, {"unavailable image", false, true}, {"unconfirmed cleanup", true, false}, {"both unavailable", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			imageStarted, scanStarted := make(chan struct{}), make(chan struct{})
			r := &DockerRunner{Isolation: "trusted", command: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				var other <-chan struct{}
				fail, output := false, ""
				switch args[0] {
				case "ps":
					close(scanStarted)
					fail, other = tc.cleanupFails, imageStarted
				case "image":
					close(imageStarted)
					fail, other, output = tc.imageFails, scanStarted, id+" linux"
				default:
					t.Errorf("unexpected command %s", args[0])
					return helperCommand(ctx, 1, "")
				}
				select {
				case <-other:
				case <-ctx.Done():
					t.Error("preflight operations did not overlap")
				}
				if fail {
					return helperCommand(ctx, 1, "")
				}
				return helperCommand(ctx, 0, output)
			}}
			timings := &jobTimings{}
			got, err := r.ReadyRuntime(context.WithValue(ctx, jobTimingKey{}, timings), "python")
			if timings.stages[stageImage].count != 1 || timings.stages[stageRecovery].count != 1 {
				t.Fatal("both checks must finish and report before readiness returns")
			}
			if tc.cleanupFails || tc.imageFails {
				if err == nil || got != "" {
					t.Fatal("failed preflight released an image")
				}
				if tc.cleanupFails && !strings.Contains(err.Error(), "cleanup") {
					t.Fatal("lost cleanup failure")
				}
			} else if err != nil || got != id {
				t.Fatalf("ready: %v", err)
			}
		})
	}
}

func TestWorkerReadinessCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Simulate both subprocesses finishing successfully as the lease expires.
	r := &DockerRunner{Isolation: "trusted", command: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		switch args[0] {
		case "ps":
			return helperCommand(context.WithoutCancel(ctx), 0, "")
		case "image":
			cancel()
			return helperCommand(context.WithoutCancel(ctx), 0, "sha256:"+strings.Repeat("a", 64)+" linux")
		default:
			t.Errorf("unexpected command %s", args[0])
			return helperCommand(ctx, 1, "")
		}
	}}
	if id, err := r.ReadyRuntime(ctx, "python"); id != "" || err != context.Canceled {
		t.Fatalf("canceled readiness returned %q, %v", id, err)
	}
}
