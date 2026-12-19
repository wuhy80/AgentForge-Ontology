package integration_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

// These are independent, cumulative, server-wide counters. In particular
// data fsyncs cannot stand in for log fsyncs, and neither counts transactions.
// Innodb_os_log_written is in bytes. Com_commit counts explicit statements.
var dataProcessCommitNames = [...]string{
	"Innodb_log_write_requests", "Innodb_log_writes", "Innodb_os_log_written",
	"Innodb_log_waits", "Innodb_os_log_fsyncs", "Innodb_data_fsyncs",
	"Innodb_data_writes", "Com_commit",
}

type dataProcessCommitCounters [len(dataProcessCommitNames)]struct {
	value   uint64
	present bool
}

func (c *dataProcessCommitCounters) record(name, raw string) bool {
	for i, key := range dataProcessCommitNames {
		if strings.EqualFold(name, key) {
			value, err := strconv.ParseUint(raw, 10, 64)
			c[i].value, c[i].present = value, err == nil
			return true
		}
	}
	return false
}

type dataProcessCommitWindow struct {
	start, previous dataProcessCommitCounters
	reset           [len(dataProcessCommitNames)]bool
}

// Each sample is relative to the start of this phase, not the preceding
// sample. Once a reset is seen, later growth cannot repair the lost interval.
func (w *dataProcessCommitWindow) observe(current dataProcessCommitCounters) string {
	var fields strings.Builder
	for i, name := range dataProcessCommitNames {
		if i > 0 {
			fields.WriteByte(' ')
		}
		first, previous, last := w.start[i], w.previous[i], current[i]
		if last.present {
			if previous.present && last.value < previous.value {
				w.reset[i] = true
			}
			w.previous[i] = last
		}
		value := "unavailable"
		if first.present && last.present {
			if w.reset[i] {
				value = "reset"
			} else {
				value = strconv.FormatUint(last.value-first.value, 10)
			}
		}
		fmt.Fprintf(&fields, "%s_delta=%s", strings.ToLower(name), value)
	}
	return fields.String()
}

func (w *dataProcessCommitWindow) report(t *testing.T, round int, phase, window string, elapsed time.Duration, current dataProcessCommitCounters) {
	t.Helper()
	t.Logf("data_process_commit_io round=%d phase=%s window=%s whole_isolated_server=true elapsed_ms=%d %s",
		round, phase, window, elapsed.Milliseconds(), w.observe(current))
}

// Included in TestDataProcessResourceEvidence so the existing isolated
// load script's exact test filter also exercises these cases without MySQL.
func checkDataProcessCommitIO(t *testing.T) {
	var before, after dataProcessCommitCounters
	for i, name := range dataProcessCommitNames {
		if !strings.Contains(dataProcessGlobalStatus, "'"+name+"'") {
			t.Fatalf("status query omitted %s", name)
		}
		before.record(name, "100")
		after.record(name, strconv.Itoa(100+i))
	}
	if after.record("Innodb_data_written", "17") {
		t.Fatal("optional counters intercepted required byte evidence")
	}
	window := dataProcessCommitWindow{start: before, previous: before}
	want := "innodb_log_write_requests_delta=0 innodb_log_writes_delta=1 innodb_os_log_written_delta=2 " +
		"innodb_log_waits_delta=3 innodb_os_log_fsyncs_delta=4 innodb_data_fsyncs_delta=5 innodb_data_writes_delta=6 com_commit_delta=7"
	if got := window.observe(after); got != want {
		t.Fatalf("commit counters: %s", got)
	}

	var partial dataProcessCommitCounters
	partial.record("innodb_data_fsyncs", "110")
	partial.record("Innodb_log_waits", "-1")
	partial.record("Innodb_log_writes", "not-a-number")
	partial.record("Innodb_os_log_written", "18446744073709551616")
	for _, pair := range [][2]dataProcessCommitCounters{{partial, after}, {before, partial}, {partial, partial}} {
		missing := dataProcessCommitWindow{start: pair[0], previous: pair[0]}
		got := missing.observe(pair[1])
		if strings.Count(got, "=unavailable") != len(dataProcessCommitNames)-1 || !strings.Contains(got, "innodb_os_log_fsyncs_delta=unavailable") {
			t.Fatalf("missing or malformed counter reported as measured: %s", got)
		}
	}
	// A counter can fall below a previous sample while still exceeding
	// its initial value. A reset must remain visible in the phase summary.
	if got := window.observe(dataProcessCommitCounters{}); strings.Count(got, "=unavailable") != len(dataProcessCommitNames) {
		t.Fatalf("empty snapshot reported as measured: %s", got)
	}
	after.record("Innodb_data_fsyncs", "103")
	after.record("Innodb_os_log_written", "18446744073709551615")
	got := window.observe(after)
	if !strings.Contains(got, "innodb_data_fsyncs_delta=reset") || !strings.Contains(got, "innodb_os_log_written_delta=18446744073709551515") {
		t.Fatalf("counter regression or unsigned byte delta lost: %s", got)
	}
	after.record("Innodb_data_fsyncs", "200")
	after.record("Innodb_log_writes", "1")
	got = window.observe(after)
	if strings.Count(got, "=reset") != 2 || !strings.Contains(got, "innodb_log_writes_delta=reset") ||
		!strings.Contains(got, "innodb_os_log_fsyncs_delta=4") {
		t.Fatalf("reset masked or unrelated counters affected: %s", got)
	}
	next := dataProcessCommitWindow{start: after, previous: after}
	if got := next.observe(after); strings.Count(got, "=0") != len(dataProcessCommitNames) {
		t.Fatalf("reset crossed a phase boundary: %s", got)
	}
}
