package integration_test

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestExecutionSoakClaimToFinish(t *testing.T) {
	// Opposite queue and processing times give every job the same end-to-end
	// time. Subtracting the two series' percentiles would give the wrong tail.
	var tenants [2]soakTimings
	created := time.Unix(0, 0)
	for i := 1; i <= 100; i++ {
		tenant := 0
		if i%10 == 0 {
			tenant = 1
		}
		claimed := created.Add(time.Duration(i) * time.Millisecond)
		tenants[tenant].record(created, claimed, created.Add(101*time.Millisecond))
	}
	all := slices.Concat(tenants[0].claimToFinishMS, tenants[1].claimToFinishMS)
	if got := soakClaimMetrics(all); got != "claim_to_finish_count=100 claim_to_finish_mean_ms=50.500 claim_to_finish_P95_ms=95 claim_to_finish_P99_ms=99" {
		t.Fatalf("unexpected per-job summary: %s", got)
	}
	if got := soakClaimMetrics(tenants[1].claimToFinishMS); got != "claim_to_finish_count=10 claim_to_finish_mean_ms=46.000 claim_to_finish_P95_ms=91 claim_to_finish_P99_ms=91" {
		t.Fatalf("unexpected light tenant summary: %s", got)
	}
	if got := soakClaimMetrics(nil); got != "claim_to_finish_count=0" {
		t.Fatalf("empty window reported latency: %s", got)
	}
	if all[0] != 100 || tenants[1].queueMS[0] != 10 || tenants[1].finishMS[0] != 101 {
		t.Fatal("timings lost job order or changed existing latency series")
	}
	// Subtract timestamps before truncating to whole milliseconds.
	var short soakTimings
	short.record(created, created.Add(900*time.Microsecond), created.Add(1100*time.Microsecond))
	if short.claimToFinishMS[0] != 0 || short.finishMS[0] != 1 {
		t.Fatal("claim timing was derived from rounded end-to-end and queue values")
	}
}

func TestExecutionSoakSampleOccupancyAndLimits(t *testing.T) {
	var hot, light soakSample
	oldest := time.Now().Add(-2 * time.Second).UTC().Format(time.RFC3339Nano)
	for _, row := range []struct {
		tenant *soakSample
		status string
		count  int
	}{
		{&hot, "queued", 29}, {&hot, "job_running", 2}, {&hot, "committing", 1},
		{&hot, "succeeded", 18}, {&hot, "failed", 1},
		{&light, "committing", 1}, {&light, "succeeded", 2},
	} {
		if err := row.tenant.addStatus(row.status, row.count, oldest); err != nil {
			t.Fatal(err)
		}
	}
	current := soakSnapshot{at: 5 * time.Second, tenants: [2]soakSample{hot, light}}
	total, line := current.sampleMetrics(soakSnapshot{}, [2]int{54, 3}, [2]int{3, 0})
	if total.running() != 4 || total.pending() != 33 || total.failed != 1 || light.oldest <= 0 || light.oldestStatus != "committing" {
		t.Fatalf("incorrect aggregate or missing committing age: %+v", total)
	}
	for _, part := range []string{
		"offered=[54 3] limited=[3 0] queued=29 running=4 completed=20 failed=1",
		"tenant_queued=[29 0] tenant_completed=[18 2]",
		"job_running=2 committing=2 tenant_job_running=[2 0] tenant_committing=[1 1] tenant_pending=[32 1]",
		"interval_s=5.000 interval_completed_per_s=4.000 tenant_interval_completed_per_s=[3.600 0.400]",
	} {
		if !strings.Contains(line, part) {
			t.Fatalf("missing %q in sample %q", part, line)
		}
	}
}

func TestExecutionSoakIntervalCompletionRates(t *testing.T) {
	previous := soakSnapshot{at: 10 * time.Second, tenants: [2]soakSample{{succeeded: 30}, {succeeded: 4}}}
	current := previous
	current.at += 2500 * time.Millisecond
	current.tenants[0].succeeded += 6
	current.tenants[1].succeeded++
	if got := current.intervalMetrics(previous); got != "interval_s=2.500 interval_completed_per_s=2.800 tenant_interval_completed_per_s=[2.400 0.400]" {
		t.Fatalf("expected deltas over actual elapsed time: %s", got)
	}
	idle := current
	idle.at += time.Second
	if got := idle.intervalMetrics(current); got != "interval_s=1.000 interval_completed_per_s=0.000 tenant_interval_completed_per_s=[0.000 0.000]" {
		t.Fatalf("idle interval counted prior work: %s", got)
	}
	if got := current.intervalMetrics(current); !strings.Contains(got, "unavailable") {
		t.Fatalf("invalid interval produced a rate: %s", got)
	}
	idle.tenants[1].succeeded--
	if got := idle.intervalMetrics(current); !strings.Contains(got, "unavailable") {
		t.Fatalf("decreasing counter produced a rate: %s", got)
	}
}
