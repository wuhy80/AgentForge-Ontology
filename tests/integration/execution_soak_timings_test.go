package integration_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Accept only the worker's fixed records, with or without Go's log timestamp.
// Neither unrecognized stderr nor arbitrary keys are copied to test output.
const soakLogPrefix = `^(?:[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)? )?`

var soakWorkerEvidence = regexp.MustCompile(soakLogPrefix + `(execution job (?:claimed attempt=[0-9]+ queue_age_ms=[0-9]+|attempt=[0-9]+ status=(?:queued|failed|succeeded|timed_out|canceled) code=[a-z_]{0,64} age_ms=[0-9]+))\r?$`)
var soakFirstSuccess = regexp.MustCompile(soakLogPrefix + `execution job_timing resume=false attempt=1 saved=true succeeded=true `)

type soakStageSamples struct {
	us    []int64
	calls uint64
}

func (s soakStageSamples) summary() string {
	var sum float64
	for _, us := range s.us {
		sum += float64(us)
	}
	return fmt.Sprintf("samples=%d calls=%d mean_us=%.3f P95_us=%d P99_us=%d",
		len(s.us), s.calls, sum/float64(len(s.us)), soakPercentile(s.us, 95), soakPercentile(s.us, 99))
}

// Both soak workloads run Python. A stage with multiple calls (access
// rechecks or a container replacement) contributes one elapsed value per job.
func soakTimingStages(workload string) []string {
	names := []string{"total", "access", "ready", "recovery", "image", "runner", "create", "start", "python_ack", "cleanup"}
	if workload == "managed-create" {
		names = append(names, "prepare", "data")
	}
	return append(names, "finish")
}

func collectSoakWorkerTimings(logs []bytes.Buffer, names []string) ([]soakStageSamples, int) {
	stages := make([]soakStageSamples, len(names))
	durations := make([]int64, len(names))
	calls := make([]uint64, len(names))
	invalid := 0
	for i := range logs {
	lines:
		for raw := range bytes.Lines(logs[i].Bytes()) {
			prefix := soakFirstSuccess.Find(raw)
			if prefix == nil {
				continue
			}
			fields := strings.Fields(string(raw[len(prefix):]))
			// The worker emits total_us once, then ordered stage_us/stage_n pairs.
			if len(fields) != 2*len(names)-1 {
				invalid++
				continue
			}
			for index, name := range names {
				value, ok := strings.CutPrefix(fields[0], name+"_us=")
				fields = fields[1:]
				us, err := strconv.ParseUint(value, 10, 63)
				if !ok || err != nil {
					invalid++
					continue lines
				}
				durations[index], calls[index] = int64(us), 1
				if index > 0 {
					value, ok = strings.CutPrefix(fields[0], name+"_n=")
					fields = fields[1:]
					n, err := strconv.ParseUint(value, 10, 32)
					if !ok || err != nil || n == 0 {
						invalid++
						continue lines
					}
					calls[index] = n
				}
			}
			// Append atomically only after validating the entire record.
			for index := range stages {
				stages[index].us = append(stages[index].us, durations[index])
				stages[index].calls += calls[index]
			}
		}
	}
	return stages, invalid
}

// Failed attempts may stop before any particular stage. Keep only fixed
// timing fields in emission order, never a free-form worker log message.
var soakOtherTiming = func() *regexp.Regexp {
	pattern := soakLogPrefix + `(execution job_timing resume=(?:true|false) attempt=[0-9]+ saved=(?:true|false) succeeded=(?:true|false) total_us=[0-9]+`
	for _, name := range soakTimingStages("managed-create")[1:] {
		pattern += "(?: " + name + "_us=[0-9]+ " + name + "_n=[1-9][0-9]*)?"
	}
	return regexp.MustCompile(pattern + `)\r?$`)
}()

// Keep retries even when hundreds of normal first claims follow. Only
// fixed, anonymous fields may be copied from the workers' stderr.
func soakRetryEvidence(log []byte) (int, []string) {
	var result []string
	total := 0
	for raw := range bytes.Lines(log) {
		match := soakWorkerEvidence.FindSubmatch(bytes.TrimSuffix(raw, []byte("\n")))
		if match == nil && !soakFirstSuccess.Match(raw) {
			match = soakOtherTiming.FindSubmatch(bytes.TrimSuffix(raw, []byte("\n")))
		}
		if match == nil || bytes.HasPrefix(match[1], []byte("execution job claimed attempt=1 ")) {
			continue
		}
		total++
		if len(result) < 16 {
			result = append(result, string(match[1]))
		}
	}
	return total, result
}

func TestExecutionSoakRetryEvidence(t *testing.T) {
	const retry = "execution job attempt=1 status=queued code=runtime_unavailable age_ms=553"
	const second = "execution job claimed attempt=2 queue_age_ms=5619"
	raw := "2026/12/20 00:00:01 " + retry + "\r\n" + second + "\n" + strings.Repeat("execution job claimed attempt=1 queue_age_ms=2\n", 200) + retry + " extra\nprivate " + second + "\n"
	n, lines := soakRetryEvidence([]byte(raw))
	if n != 2 || len(lines) != 2 || lines[0] != retry || lines[1] != second {
		t.Fatal("retries lost or invalid worker evidence")
	}
	const failed = "execution job_timing resume=false attempt=1 saved=true succeeded=false total_us=400 ready_us=230 ready_n=1 finish_us=10 finish_n=1"
	success := strings.Replace(failed, "succeeded=false", "succeeded=true", 1)
	recovered := strings.Replace(success, "attempt=1", "attempt=2", 1)
	for _, bad := range []string{success, "private " + failed, failed + " secret=1", failed + " ready_us=1 ready_n=1", failed + " data_us=1 data_n=1"} {
		if n, _ := soakRetryEvidence([]byte(bad)); n != 0 {
			t.Fatal("unrecognized or first-success timing included")
		}
	}
	n, lines = soakRetryEvidence([]byte("2026/12/20 00:00:01 " + failed + "\r\n" + recovered))
	if n != 2 || lines[0] != failed || lines[1] != recovered {
		t.Fatal("failed or recovered timing lost")
	}
	n, lines = soakRetryEvidence([]byte(strings.Repeat(second+"\n", 50)))
	if n != 50 || len(lines) != 16 {
		t.Fatal("retry evidence limit")
	}
}

func finishSoakWorkers(t *testing.T, stop func(), logs []bytes.Buffer, workload string, round, expected int) {
	t.Helper()
	stop()
	for i := range logs {
		count, evidence := soakRetryEvidence(logs[i].Bytes())
		if count > 0 {
			t.Logf("soak_attempt_events round=%d worker=%d total=%d omitted=%d", round, i, count, count-len(evidence))
			for _, line := range evidence {
				t.Logf("soak_attempt_event round=%d worker=%d %s", round, i, line)
			}
		}
	}
	if expected < 0 || os.Getenv("ONTOLOGY_EXECUTION_JOB_TIMINGS") != "1" {
		return
	}
	names := soakTimingStages(workload)
	stages, invalid := collectSoakWorkerTimings(logs, names)
	observed := len(stages[0].us)
	t.Logf("soak_worker_timings round=%d scope=including_warmup expected=%d first_success=%d invalid=%d", round, expected, observed, invalid)
	for i, stage := range stages {
		if len(stage.us) > 0 {
			t.Logf("soak_worker_stage round=%d scope=including_warmup stage=%s %s", round, names[i], stage.summary())
		}
	}
	if observed != expected || invalid != 0 {
		t.Errorf("soak worker timing samples mismatch: expected=%d observed=%d invalid=%d", expected, observed, invalid)
	}
}

func TestExecutionSoakWorkerTimings(t *testing.T) {
	t.Setenv("ONTOLOGY_EXECUTION_JOB_TIMINGS", "1")
	const prefix = "execution job_timing resume=false attempt=1 saved=true succeeded=true "
	const line = prefix + "total_us=1200000 access_us=100 access_n=4 ready_us=80 ready_n=1 recovery_us=35 recovery_n=1 image_us=41 image_n=1 runner_us=1100000 runner_n=1 create_us=50000 create_n=2 start_us=900000 start_n=2 python_ack_us=800000 python_ack_n=1 cleanup_us=120000 cleanup_n=2 prepare_us=100 prepare_n=1 data_us=80000 data_n=1 finish_us=200 finish_n=1"
	// One warmup and one measured admission. Any rejected offers have no
	// sample. The last line is available only when the worker is stopped.
	started := 0
	logs, stop := startSoakWorkers(2, func(w io.Writer) func() {
		started++
		if started == 1 {
			fmt.Fprint(w, "2026/12/19 00:01:02 "+line+"\r\n")
			return func() {}
		}
		return func() { fmt.Fprintln(w, strings.Replace(line, "total_us=1200000", "total_us=800000", 1)) }
	})
	for _, other := range []string{"private " + line, "other private output",
		strings.Replace(line, "resume=false", "resume=true", 1),
		strings.Replace(line, "attempt=1", "attempt=2", 1),
		strings.Replace(line, "saved=true", "saved=false", 1),
		strings.Replace(line, "succeeded=true", "succeeded=false", 1)} {
		logs[1].WriteString(other + "\n")
	}
	finishSoakWorkers(t, stop, logs, "managed-create", 1, 2)
	stages, invalid := collectSoakWorkerTimings(logs, soakTimingStages("managed-create"))
	if invalid != 0 || stages[0].summary() != "samples=2 calls=2 mean_us=1000000.000 P95_us=1200000 P99_us=1200000" ||
		stages[1].summary() != "samples=2 calls=8 mean_us=100.000 P95_us=100 P99_us=100" {
		t.Fatal("expected one sample per job without adding nested stages or dividing by call count")
	}
	compute := strings.Replace(line, "prepare_us=100 prepare_n=1 data_us=80000 data_n=1 ", "", 1)
	logs = []bytes.Buffer{{}}
	logs[0].WriteString(compute + "\n")
	finishSoakWorkers(t, func() {}, logs, "compute", 2, 1)
	for _, malformed := range []string{
		compute + " private=extra", strings.Replace(compute, "access_n=4", "access_n=0", 1),
		strings.Replace(compute, "finish_us=200", "finish_us=-1", 1),
		strings.Replace(compute, "ready_us=80", "access_us=80", 1), prefix + "total_us=1",
	} {
		logs[0].WriteString(malformed + "\n")
	}
	stages, invalid = collectSoakWorkerTimings(logs, soakTimingStages("compute"))
	if invalid != 5 || len(stages[0].us) != 1 || len(stages[len(stages)-1].us) != 1 {
		t.Fatal("partial or malformed samples affected stage counts")
	}
	// Incomplete windows and disabled timing collection must not add a gate.
	finishSoakWorkers(t, func() {}, logs, "compute", 3, -1)
	t.Setenv("ONTOLOGY_EXECUTION_JOB_TIMINGS", "0")
	finishSoakWorkers(t, func() {}, logs, "compute", 4, 99)
	if soakWorkerEvidence.MatchString("unknown execution job claimed attempt=1 queue_age_ms=4") ||
		soakWorkerEvidence.MatchString("execution job claimed attempt=1 queue_age_ms=4 private") ||
		!soakWorkerEvidence.MatchString("2026/12/19 00:01:01 execution job claimed attempt=1 queue_age_ms=4") {
		t.Fatal("unexpected worker failure evidence filter")
	}
}
