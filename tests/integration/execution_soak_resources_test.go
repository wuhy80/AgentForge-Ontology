package integration_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// Snapshot only the API and worker child processes of the current round.
// The Python containers and the caller's test process are outside this set.
var readSoakWorkingSet func(int) (uint64, error)

type soakResourceWindow struct {
	pids                 []int // API first, followed by workers in launch order
	start                time.Time
	cpu                  []time.Duration
	first, last          dataProcessDatabaseMetrics
	samples              int
	apiPeak, workerPeak  uint64
	connections, running int64
}

func (w *soakResourceWindow) readCPU() ([]time.Duration, error) {
	if readDataProcessCPU == nil {
		return nil, nil
	}
	snapshot := make([]time.Duration, len(w.pids))
	for i, pid := range w.pids {
		cpu, err := readDataProcessCPU(pid)
		if err != nil {
			return nil, fmt.Errorf("soak process %d CPU unavailable", i)
		}
		snapshot[i] = cpu
	}
	return snapshot, nil
}

// Use the largest observed sum, not the sum of independent peaks.
func (w *soakResourceWindow) observe(status dataProcessDatabaseMetrics, read func(int) (uint64, error)) error {
	var api, workers uint64
	if read != nil {
		for i, pid := range w.pids {
			bytes, err := read(pid)
			if err != nil || bytes == 0 {
				return fmt.Errorf("soak process %d working set unavailable", i)
			}
			if i == 0 {
				api = bytes
			} else {
				workers += bytes
			}
		}
	}
	if status.threads <= 0 || status.running <= 0 {
		return fmt.Errorf("missing soak connection gauges")
	}
	if w.samples == 0 {
		w.first = status
	} else if status.bytesRead < w.last.bytesRead || status.bytesWritten < w.last.bytesWritten || status.lockWaits < w.last.lockWaits || status.lockWaitMS < w.last.lockWaitMS {
		return fmt.Errorf("soak database counters decreased")
	}
	w.apiPeak = max(w.apiPeak, api)
	w.workerPeak = max(w.workerPeak, workers)
	w.connections = max(w.connections, status.threads)
	w.running = max(w.running, status.running)
	w.samples++
	w.last = status
	return nil
}

func (w *soakResourceWindow) sample(ctx context.Context, db *sql.DB) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	status, err := readDataProcessGlobalStatus(ctx, db)
	if err != nil {
		return fmt.Errorf("soak global status unavailable")
	}
	return w.observe(status, readSoakWorkingSet)
}

func (w *soakResourceWindow) begin(ctx context.Context, db *sql.DB) error {
	if err := w.sample(ctx, db); err != nil {
		return err
	}
	cpu, err := w.readCPU()
	w.cpu = cpu
	w.start = time.Now()
	return err
}

func (w *soakResourceWindow) metrics(after []time.Duration, elapsed time.Duration) (string, error) {
	if w.samples < 2 || elapsed <= 0 || len(w.cpu) != len(after) || len(after) != 0 && (len(after) < 2 || len(after) != len(w.pids)) {
		return "", fmt.Errorf("incomplete soak resource window")
	}
	cpu := "cpu=unavailable"
	if len(after) > 0 {
		var total time.Duration
		for i, v := range after {
			if v < w.cpu[i] {
				return "", fmt.Errorf("soak CPU counter decreased")
			}
			if i > 0 {
				total += v - w.cpu[i]
			}
		}
		api := after[0] - w.cpu[0]
		cpu = fmt.Sprintf("api_cpu_ms=%d worker_cpu_ms=%d api_cores=%.4f worker_cores=%.4f", api.Milliseconds(), total.Milliseconds(), float64(api)/float64(elapsed), float64(total)/float64(elapsed))
	}
	memory := "working_set=unavailable"
	if w.apiPeak > 0 && w.workerPeak > 0 {
		memory = fmt.Sprintf("api_peak_bytes=%d worker_peak_bytes=%d", w.apiPeak, w.workerPeak)
	}
	return fmt.Sprintf("elapsed_ms=%d samples=%d %s %s connections_peak=%d running_peak=%d innodb_read_bytes=%d innodb_written_bytes=%d row_lock_waits=%d row_lock_ms=%d", elapsed.Milliseconds(), w.samples, cpu, memory, w.connections, w.running, w.last.bytesRead-w.first.bytesRead, w.last.bytesWritten-w.first.bytesWritten, w.last.lockWaits-w.first.lockWaits, w.last.lockWaitMS-w.first.lockWaitMS), nil
}

func (w *soakResourceWindow) finish(ctx context.Context, db *sql.DB) (string, error) {
	elapsed := time.Since(w.start)
	after, err := w.readCPU()
	if err != nil {
		return "", err
	}
	if err := w.sample(ctx, db); err != nil {
		return "", err
	}
	return w.metrics(after, elapsed)
}

func (w *soakResourceWindow) reportPartial(t *testing.T, db *sql.DB, round int) {
	t.Helper()
	metrics, err := w.finish(t.Context(), db)
	if err != nil {
		t.Logf("soak_partial_resources round=%d unavailable=%v", round, err)
		return
	}
	t.Logf("soak_partial_resources round=%d %s", round, metrics)
}

func (w *soakResourceWindow) report(t *testing.T, db *sql.DB, round int) {
	t.Helper()
	metrics, err := w.finish(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("soak_resources round=%d %s", round, metrics)
}

func TestExecutionSoakResources(t *testing.T) {
	w := soakResourceWindow{pids: []int{1, 2, 3}, cpu: []time.Duration{time.Second, 0, 0}}
	status := dataProcessDatabaseMetrics{threads: 3, running: 1, bytesRead: 10, bytesWritten: 20, lockWaits: 4, lockWaitMS: 20}
	memory := []uint64{3, 20, 5}
	read := func(pid int) (uint64, error) { return memory[pid-1], nil }
	if err := w.observe(status, read); err != nil {
		t.Fatal(err)
	}
	memory = []uint64{2, 10, 18}
	status.bytesRead += 100
	status.bytesWritten += 101
	status.lockWaits++
	status.lockWaitMS += 2
	status.running = 2
	if err := w.observe(status, read); err != nil {
		t.Fatal(err)
	}
	after := []time.Duration{1500 * time.Millisecond, time.Second, 2 * time.Second}
	got, err := w.metrics(after, 2*time.Second)
	if err != nil || got != "elapsed_ms=2000 samples=2 api_cpu_ms=500 worker_cpu_ms=3000 api_cores=0.2500 worker_cores=1.5000 api_peak_bytes=3 worker_peak_bytes=28 connections_peak=3 running_peak=2 innodb_read_bytes=100 innodb_written_bytes=101 row_lock_waits=1 row_lock_ms=2" {
		t.Fatalf("metrics %s %v", got, err)
	}
	after[0] = 0
	if _, err := w.metrics(after, time.Second); err == nil {
		t.Fatal("CPU reset accepted")
	}
	status.lockWaits--
	if w.observe(status, read) == nil {
		t.Fatal("counter reset accepted")
	}
	memory[1] = 0
	if w.observe(w.last, read) == nil || w.samples != 2 {
		t.Fatal("invalid memory observation")
	}
	w = soakResourceWindow{}
	if w.observe(status, nil) != nil || w.observe(status, nil) != nil {
		t.Fatal("unsupported platform")
	}
	got, err = w.metrics(nil, time.Second)
	if err != nil || got != "elapsed_ms=1000 samples=2 cpu=unavailable working_set=unavailable connections_peak=3 running_peak=2 innodb_read_bytes=0 innodb_written_bytes=0 row_lock_waits=0 row_lock_ms=0" {
		t.Fatalf("missing values %s %v", got, err)
	}
}
