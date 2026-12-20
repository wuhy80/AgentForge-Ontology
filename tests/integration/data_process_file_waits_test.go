package integration_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// No file paths, per-connection identifiers, SQL text or row contents.
// MISC includes sync, open, close, etc. It cannot identify an fsync.
const dataFileQuery = `
 SELECT i.NAME, i.ENABLED='YES' AND i.TIMED='YES'
  AND c.ENABLED='YES' AND (i.NAME<>'wait/io/file/sql/binlog' OR @@GLOBAL.log_bin=1),
  f.COUNT_WRITE, f.SUM_TIMER_WRITE, f.MAX_TIMER_WRITE, f.SUM_NUMBER_OF_BYTES_WRITE,
  f.COUNT_MISC, f.SUM_TIMER_MISC, f.MAX_TIMER_MISC
 FROM performance_schema.setup_instruments i
 JOIN performance_schema.setup_consumers c ON c.NAME='global_instrumentation'
 JOIN performance_schema.file_summary_by_event_name f ON f.EVENT_NAME=i.NAME
 WHERE i.NAME IN ('wait/io/file/innodb/innodb_log_file','wait/io/file/innodb/innodb_data_file','wait/io/file/sql/binlog')`

var dataFileEvents = [...]struct{ name, label string }{
	{"wait/io/file/innodb/innodb_log_file", "redo"},
	{"wait/io/file/innodb/innodb_data_file", "data"},
	{"wait/io/file/sql/binlog", "binlog"},
}

type dataFileOp struct{ count, totalPS, peakPS sql.Null[uint64] }
type dataFileStats struct {
	enabled     bool
	write, misc dataFileOp
	bytes       sql.Null[uint64]
}
type dataFileSnapshot struct {
	events  [len(dataFileEvents)]dataFileStats
	elapsed time.Duration
}

// A failed read cannot be reported as zero file I/O.
func readDataFileSnapshot(ctx context.Context, db *sql.DB) (snap dataFileSnapshot, err error) {
	started := time.Now()
	defer func() { snap.elapsed = time.Since(started) }()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, dataFileQuery)
	if err != nil {
		return snap, err
	}
	defer rows.Close()
	seen := [len(dataFileEvents)]bool{}
	for rows.Next() {
		var name string
		var f dataFileStats
		if err := rows.Scan(&name, &f.enabled, &f.write.count, &f.write.totalPS, &f.write.peakPS, &f.bytes, &f.misc.count, &f.misc.totalPS, &f.misc.peakPS); err != nil {
			return snap, err
		}
		found := false
		for i, e := range dataFileEvents {
			if name != e.name {
				continue
			}
			if seen[i] {
				return snap, fmt.Errorf("duplicate MySQL file instrument")
			}
			snap.events[i] = f
			seen[i] = true
			found = true
			break
		}
		if !found {
			return snap, fmt.Errorf("unexpected MySQL file instrument")
		}
	}
	return snap, rows.Err()
}

// Counters cover the entire isolated server. Only a newly set high-water
// mark establishes an interval maximum.
func fileOpMetrics(a, b dataFileOp) string {
	if !a.count.Valid || !a.totalPS.Valid || !a.peakPS.Valid || !b.count.Valid || !b.totalPS.Valid || !b.peakPS.Valid {
		return "status=unavailable"
	}
	if b.count.V < a.count.V || b.totalPS.V < a.totalPS.V || b.peakPS.V < a.peakPS.V {
		return "status=reset"
	}
	n, ps := b.count.V-a.count.V, b.totalPS.V-a.totalPS.V
	if a.peakPS.V > a.totalPS.V || b.peakPS.V > b.totalPS.V || n == 0 && ps != 0 || b.peakPS.V > a.peakPS.V && (n == 0 || b.peakPS.V > ps) {
		return "status=inconsistent"
	}
	if n > 0 && (ps == 0 || b.peakPS.V == 0) {
		return "status=unavailable"
	}
	peak := "unknown"
	if b.peakPS.V > a.peakPS.V {
		peak = fmt.Sprint(b.peakPS.V)
	}
	return fmt.Sprintf("status=available operations=%d total_ps=%d peak_ps=%s", n, ps, peak)
}

func fileMetrics(before, after dataFileStats) (write, misc string) {
	if !before.enabled || !after.enabled {
		return "status=unavailable", "status=unavailable"
	}
	misc = fileOpMetrics(before.misc, after.misc)
	write = fileOpMetrics(before.write, after.write)
	if !before.bytes.Valid || !after.bytes.Valid {
		return write + " bytes=unavailable", misc
	}
	if after.bytes.V < before.bytes.V {
		return "status=reset", misc
	}
	bytes := after.bytes.V - before.bytes.V
	if bytes > 0 && before.write.count.Valid && after.write.count.Valid && before.write.count.V == after.write.count.V {
		return "status=inconsistent", misc
	}
	return fmt.Sprintf("%s bytes=%d", write, bytes), misc
}

func reportDataFiles(t *testing.T, round int, phase, window string, from, to time.Duration, before, after dataFileSnapshot) {
	t.Helper()
	t.Logf("data_process_file_sample round=%d phase=%s window=%s from_us=%d to_us=%d preceding_read_us=%d read_us=%d", round, phase, window, from.Microseconds(), to.Microseconds(), before.elapsed.Microseconds(), after.elapsed.Microseconds())
	for i, e := range dataFileEvents {
		write, misc := fileMetrics(before.events[i], after.events[i])
		t.Logf("data_process_file_io round=%d phase=%s window=%s to_us=%d file=%s op=write %s", round, phase, window, to.Microseconds(), e.label, write)
		t.Logf("data_process_file_io round=%d phase=%s window=%s to_us=%d file=%s op=misc %s", round, phase, window, to.Microseconds(), e.label, misc)
	}
}

func TestDataProcessFileWaits(t *testing.T) {
	for _, value := range []string{"", "0", "1", "yes"} {
		cfg, err := readDataProcessLoadConfig(func(key string) string {
			if key == "ONTOLOGY_TEST_DATA_PROCESS_FILE_WAITS" {
				return value
			}
			return ""
		})
		if (err != nil) != (value == "yes") || cfg.fileWaits != (value == "1") {
			t.Fatalf("file waits opt-in %q", value)
		}
	}
	counter := func(n uint64) sql.Null[uint64] { return sql.Null[uint64]{Valid: true, V: n} }
	op := func(n, sum, peak uint64) dataFileOp { return dataFileOp{counter(n), counter(sum), counter(peak)} }
	a := op(3, 12, 6)
	for _, tc := range []struct {
		after dataFileOp
		want  string
	}{
		{a, "status=available operations=0 total_ps=0 peak_ps=unknown"},
		{op(4, 14, 6), "status=available operations=1 total_ps=2 peak_ps=unknown"},
		{op(5, 24, 10), "status=available operations=2 total_ps=12 peak_ps=10"},
		{op(2, 14, 6), "status=reset"}, {op(4, 11, 6), "status=reset"}, {op(4, 14, 5), "status=reset"},
		{op(4, 12, 6), "status=unavailable"}, {dataFileOp{}, "status=unavailable"},
		{op(3, 15, 6), "status=inconsistent"}, {op(4, 15, 7), "status=inconsistent"},
	} {
		if got := fileOpMetrics(a, tc.after); got != tc.want {
			t.Fatalf("file timer %q want %q", got, tc.want)
		}
	}
	base := dataFileStats{enabled: true, write: a, misc: a, bytes: counter(20)}
	for _, enabled := range []bool{false, true} {
		changed := base
		changed.enabled = enabled
		changed.write = op(4, 22, 10)
		changed.bytes = counter(23)
		w, m := fileMetrics(base, changed)
		if !enabled && (w != "status=unavailable" || m != "status=unavailable") {
			t.Fatal("disabled file collection returned counters")
		}
		if enabled && (w != "status=available operations=1 total_ps=10 peak_ps=10 bytes=3" || m != "status=available operations=0 total_ps=0 peak_ps=unknown") {
			t.Fatal("write and miscellaneous metrics were mixed")
		}
	}
	b := base
	b.bytes = counter(19)
	if w, _ := fileMetrics(base, b); w != "status=reset" {
		t.Fatal("file bytes reset lost")
	}
	b.bytes = counter(21)
	if w, _ := fileMetrics(base, b); w != "status=inconsistent" {
		t.Fatal("file bytes without write")
	}
}
