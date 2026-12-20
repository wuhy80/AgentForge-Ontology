package integration_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// MySQL reports statement timers in picoseconds. These cumulative counters
// are shared by every connection on the isolated server, including readers.
// Do not infer the duration of an individual request from an interval.
type dataProcessCommits struct {
	count, totalPS, maxPS sql.Null[uint64]
}

func (s dataProcessCommits) available() bool {
	return s.count.Valid && s.totalPS.Valid && s.maxPS.Valid
}

// Keep the last valid reading of each counter for regression checks only.
// Deltas always require two adjacent, complete snapshots.
type dataCommitSeries struct {
	last     dataProcessCommits
	complete bool
}

func (s *dataCommitSeries) sample(after dataProcessCommits) (string, error) {
	before, adjacent := s.last, s.complete
	s.complete = after.available()
	decreased := false
	update := func(last *sql.Null[uint64], next sql.Null[uint64]) {
		if next.Valid {
			decreased = decreased || last.Valid && next.V < last.V
			*last = next
		}
	}
	update(&s.last.count, after.count)
	update(&s.last.totalPS, after.totalPS)
	update(&s.last.maxPS, after.maxPS)
	if decreased {
		value := func(v sql.Null[uint64]) string {
			if !v.Valid {
				return "unavailable"
			}
			return fmt.Sprint(v.V)
		}
		return "", fmt.Errorf("MySQL COMMIT counters decreased: count=%s->%s total_ps=%s->%s max_ps=%s->%s",
			value(before.count), value(after.count), value(before.totalPS), value(after.totalPS), value(before.maxPS), value(after.maxPS))
	}
	if !adjacent || !s.complete {
		return "commit_timing=unavailable", nil
	}
	n := after.count.V - before.count.V
	total := after.totalPS.V - before.totalPS.V
	// A new maximum must fit inside the sum of all commits since the
	// previous snapshot. Keep the count, but discard both timings if
	// these counters disagree (observed on a local MySQL fixture).
	if after.maxPS.V > before.maxPS.V && (n == 0 || after.maxPS.V > total) {
		return fmt.Sprintf("commits=%d commit_timing=inconsistent", n), nil
	}
	if n > 0 && total == 0 {
		return fmt.Sprintf("commits=%d commit_timing=unavailable", n), nil
	}
	// MAX_TIMER_WAIT is a high-water mark, not an additive counter.
	// An unchanged value cannot establish a peak in the current window.
	const psPerMicrosecond = 1_000_000
	peak := "unknown"
	if after.maxPS.V > before.maxPS.V && n > 0 {
		peak = fmt.Sprint(after.maxPS.V / psPerMicrosecond)
	}
	return fmt.Sprintf("commits=%d commit_total_us=%d commit_new_peak_us=%s", n, total/psPerMicrosecond, peak), nil
}

func (s *dataCommitSeries) report(t *testing.T, round int, phase string, from, to time.Duration, after dataProcessCommits) {
	t.Helper()
	fields, err := s.sample(after)
	if err != nil {
		t.Errorf("data_process_commit_invalid round=%d phase=%s from_ms=%d to_ms=%d %v",
			round, phase, from.Milliseconds(), to.Milliseconds(), err)
		return
	}
	t.Logf("data_process_commit_sample round=%d phase=%s from_ms=%d to_ms=%d whole_isolated_server=true %s",
		round, phase, from.Milliseconds(), to.Milliseconds(), fields)
}

func TestDataProcessCommitMetrics(t *testing.T) {
	snapshot := func(n, total, peak uint64) dataProcessCommits {
		counter := func(v uint64) sql.Null[uint64] { return sql.Null[uint64]{V: v, Valid: true} }
		return dataProcessCommits{counter(n), counter(total), counter(peak)}
	}
	base := snapshot(4, 16_000_000, 9_000_000)
	series := dataCommitSeries{last: base, complete: true}
	if fields, err := series.sample(snapshot(3, 11_000_000, 8_000_000)); err == nil || fields != "" ||
		err.Error() != "MySQL COMMIT counters decreased: count=4->3 total_ps=16000000->11000000 max_ps=9000000->8000000" {
		t.Fatal("missing before/after evidence for decreased COMMIT counters")
	}
	for _, tc := range []struct {
		after dataProcessCommits
		want  string
	}{
		{dataProcessCommits{}, "commit_timing=unavailable"},
		{base, "commits=0 commit_total_us=0 commit_new_peak_us=unknown"},
		{snapshot(7, 16_000_000, 9_000_000), "commits=3 commit_timing=unavailable"},
		{snapshot(5, 20_500_000, 9_000_000), "commits=1 commit_total_us=4 commit_new_peak_us=unknown"},
		{snapshot(6, 38_500_000, 14_500_000), "commits=2 commit_total_us=22 commit_new_peak_us=14"},
		{snapshot(196, 128_120_000_000, 18_446_744_037_979_000_000), "commits=192 commit_timing=inconsistent"},
		{snapshot(4, 32_000_000, 12_000_000), "commits=0 commit_timing=inconsistent"},
		{snapshot(5, 32_000_000, 16_000_000), "commits=1 commit_total_us=16 commit_new_peak_us=16"},
		{snapshot(3, 16_000_000, 9_000_000), ""},
		{snapshot(5, 15_000_000, 9_000_000), ""},
		{snapshot(5, 17_000_000, 8_000_000), ""},
	} {
		series := dataCommitSeries{last: base, complete: true}
		got, err := series.sample(tc.after)
		if (err != nil) != (tc.want == "") || got != tc.want {
			t.Fatalf("got %q err=%v, want %q", got, err, tc.want)
		}
	}
	series = dataCommitSeries{last: base, complete: true}
	partial := snapshot(6, 0, 9_000_000)
	partial.totalPS.Valid = false
	for _, v := range []dataProcessCommits{partial, {}, snapshot(7, 17_000_000, 9_000_000)} {
		if got, err := series.sample(v); err != nil || got != "commit_timing=unavailable" {
			t.Fatalf("delta crossed a gap: %s %v", got, err)
		}
	}
	if got, err := series.sample(snapshot(8, 18_000_000, 9_000_000)); err != nil || got != "commits=1 commit_total_us=1 commit_new_peak_us=unknown" {
		t.Fatalf("adjacent measurements did not resume: %s %v", got, err)
	}
	series.sample(dataProcessCommits{})
	if _, err := series.sample(partial); err == nil || err.Error() != "MySQL COMMIT counters decreased: count=8->6 total_ps=18000000->unavailable max_ps=9000000->9000000" {
		t.Fatalf("missing regression across a gap: %v", err)
	}
}
