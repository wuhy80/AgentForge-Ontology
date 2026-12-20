package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type processQueryCase struct {
	name  string
	spec  c.QuerySpec
	check func(c.QueryResult) error
}

// Stop only the last replica. The gateway must not silently redirect it.
func verifyProcessQueryRecovery(t *testing.T, admin *publicSecurityHTTP, base string, stops []func(), start func(int), cases []processQueryCase) {
	t.Helper()
	last := len(stops) - 1
	headers := map[string]string{"X-Fixture-Replica": strconv.Itoa(last)}
	endpoint := base + "/data/query"
	check := func(route map[string]string) {
		for _, q := range cases {
			var result c.QueryResult
			admin.request("POST", endpoint, q.spec, route, 200, &result)
			if err := q.check(result); err != nil {
				t.Fatalf("recovery check %s: %v", q.name, err)
			}
		}
	}
	stops[last]()
	admin.request("POST", endpoint, cases[0].spec, headers, 502, nil)
	if last > 0 {
		check(nil)
	}
	start(last)
	check(headers)
	t.Logf("data_process_fault replicas=%d stopped_status=502 same_port_restart=true original_session=true cases=%d", len(stops), len(cases))
}

type matrixResponse struct {
	start, end time.Time
	status     int
	err        error
}

func matrixRequest(ctx context.Context, client *http.Client, req *http.Request, check func(c.QueryResult) error) matrixResponse {
	r := matrixResponse{start: time.Now()}
	response, err := client.Do(req.WithContext(ctx))
	if err != nil {
		r.err = fmt.Errorf("query transport failed")
		return r
	}
	defer response.Body.Close()
	r.status = response.StatusCode
	const budget = 2 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, budget+1))
	r.end = time.Now()
	if err != nil || len(body) > budget || response.StatusCode != 200 || !strings.Contains(response.Header.Get("Cache-Control"), "no-store") {
		r.err = fmt.Errorf("invalid query response status=%d", response.StatusCode)
		return r
	}
	var page c.QueryResult
	if json.Unmarshal(body, &page) != nil {
		r.err = fmt.Errorf("invalid query JSON")
		return r
	}
	r.err = check(page)
	return r
}

// Require overlapping client requests to different processes. Timing starts
// at the planned arrival, including any delay in the load generator.
func matrixBatch(samples []matrixResponse, planned time.Time) ([]time.Duration, bool, error) {
	var latencies []time.Duration
	var latest, earliest time.Time
	for i, s := range samples {
		if s.err != nil {
			return nil, false, fmt.Errorf("replica=%d: %w", i, s.err)
		}
		if s.status != 200 || s.start.Before(planned) || s.end.Before(s.start) {
			return nil, false, fmt.Errorf("missing or invalid response replica=%d", i)
		}
		if i == 0 || latest.Before(s.start) {
			latest = s.start
		}
		if i == 0 || earliest.After(s.end) {
			earliest = s.end
		}
		latencies = append(latencies, s.end.Sub(planned))
	}
	return latencies, len(samples) > 1 && latest.Before(earliest), nil
}

func runProcessQueryMatrix(t *testing.T, ctx context.Context, db *sql.DB, cfg dataProcessLoadConfig, cases []processQueryCase, admin, foreign *publicSecurityHTTP, base string, pids []int) {
	t.Helper()
	endpoint := base + "/data/query"
	if len(cases) == 0 || int(cfg.warmup/cfg.interval) < len(cases) || int(cfg.duration/cfg.interval) < len(cases) {
		t.Fatal("query matrix needs every query in warmup and measurement")
	}
	bodies := make([][]byte, len(cases))
	for i, q := range cases {
		var err error
		bodies[i], err = json.Marshal(q.spec)
		if err != nil {
			t.Fatal("encode query matrix")
		}
		for replica := range cfg.replicas {
			headers := map[string]string{"X-Fixture-Replica": strconv.Itoa(replica)}
			foreign.request("POST", endpoint, q.spec, headers, 404, nil)
			var page c.QueryResult
			admin.request("POST", endpoint, q.spec, headers, 200, &page)
			if err := q.check(page); err != nil {
				t.Fatalf("%s preflight: %v", q.name, err)
			}
		}
	}
	t.Logf("query_matrix replicas=%d cases=%d interval_ms=%d warmup_s=%.3f duration_s=%.3f rounds=%d", cfg.replicas, len(cases), cfg.interval.Milliseconds(), cfg.warmup.Seconds(), cfg.duration.Seconds(), cfg.rounds)
	for round := 1; round <= cfg.rounds; round++ {
		for _, phase := range []struct {
			name     string
			duration time.Duration
		}{{"warmup", cfg.warmup}, {"measured", cfg.duration}} {
			before, err := readDataProcessMetrics(ctx, db)
			if err != nil {
				t.Fatal("matrix initial metrics")
			}
			first := dataProcessCPUSnapshot(t, pids)
			schedule := dataArrivalSchedule{duration: phase.duration, interval: cfg.interval}
			slots := make(chan struct{}, 2)
			var wg sync.WaitGroup
			type batch struct {
				index   int
				planned time.Time
				samples []matrixResponse
			}
			var batches []batch
			origin := time.Now()
			stopProbe := startDataScheduleProbe(ctx, origin, phase.duration)
			sampleCtx, stopSampling := context.WithCancel(ctx)
			sampleDone := make(chan dataSampleRun, 1)
			go func() {
				sampleDone <- sampleDataProcessWindow(sampleCtx, origin, phase.duration, cfg.sample, func() (dataProcessDatabaseMetrics, error) { return readDataProcessMetrics(ctx, db) }, func(span dataSampleSpan, m dataProcessDatabaseMetrics) {
					t.Logf("query_matrix_sample round=%d phase=%s elapsed_s=%.1f mysql_connections=%d mysql_running=%d mysql_waits=%d", round, phase.name, span.end.Seconds(), m.threads, m.running, m.waiting)
				})
			}()
			var overrun bool
		send:
			for {
				select {
				case <-ctx.Done():
					break send
				case <-time.After(time.Until(origin.Add(schedule.next()))):
				}
				now := time.Since(origin)
				index, offset, due := schedule.due(now)
				if !due {
					if now >= phase.duration {
						break
					}
					continue
				}
				select {
				case slots <- struct{}{}:
				default:
					overrun = true
					break send
				}
				i := index % len(cases)
				b := batch{i, origin.Add(offset), make([]matrixResponse, cfg.replicas)}
				batches = append(batches, b)
				reqs := make([]*http.Request, cfg.replicas)
				for replica := range reqs {
					reqs[replica] = admin.newRequest("POST", endpoint, bytes.NewReader(bodies[i]), map[string]string{"X-Fixture-Replica": strconv.Itoa(replica)})
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-slots }()
					var group sync.WaitGroup
					for replica, req := range reqs {
						group.Go(func() { b.samples[replica] = matrixRequest(ctx, admin.client, req, cases[i].check) })
					}
					group.Wait()
				}()
			}
			stopSampling()
			schedule.probe = stopProbe()
			wg.Wait()
			elapsed := time.Since(origin)
			last := dataProcessCPUSnapshot(t, pids)
			samples := <-sampleDone
			after, err := readDataProcessMetrics(ctx, db)
			if err != nil || samples.err != nil || after.examined < before.examined || after.lockWaits < before.lockWaits || after.lockWaitMS < before.lockWaitMS {
				t.Fatal("matrix database metrics missing or reset")
			}
			complete := ctx.Err() == nil && !overrun
			if complete {
				schedule.report(t, round, phase.name, samples, len(batches), cfg.sample, true)
			}
			times := make([][]time.Duration, len(cases))
			overlaps := make([]int, len(cases))
			errorsByCase, limitsByCase := make([]int, len(cases)), make([]int, len(cases))
			failures, limited := 0, 0
			for _, b := range batches {
				for _, s := range b.samples {
					if s.status == 429 {
						limited++
						limitsByCase[b.index]++
					}
					if s.err != nil {
						failures++
						errorsByCase[b.index]++
					}
				}
				latencies, overlap, err := matrixBatch(b.samples, b.planned)
				if err != nil {
					if failures <= cfg.replicas {
						t.Errorf("matrix %s: %v", cases[b.index].name, err)
					}
					continue
				}
				if overlap {
					overlaps[b.index]++
				}
				times[b.index] = append(times[b.index], latencies...)
			}
			for i, q := range cases {
				v := times[i]
				latency := "latency=unavailable"
				if len(v) > 0 {
					latency = fmt.Sprintf("p50_ms=%d p95_ms=%d p99_ms=%d", dataProcessQuantile(v, 50), dataProcessQuantile(v, 95), dataProcessQuantile(v, 99))
				}
				t.Logf("query_matrix_latency round=%d phase=%s name=%s n=%d concurrent_batches=%d errors=%d limited=%d %s", round, phase.name, q.name, len(v), overlaps[i], errorsByCase[i], limitsByCase[i], latency)
				if len(v) == 0 || cfg.replicas > 1 && overlaps[i] == 0 {
					t.Errorf("matrix missing completed load or concurrency for %s", q.name)
				}
			}
			t.Logf("query_matrix_result round=%d phase=%s batches=%d http=%d missed=%d errors=%d limited=%d drain_ms=%d mysql_examined=%d mysql_lock_waits=%d mysql_lock_ms=%d %s", round, phase.name, len(batches), len(batches)*cfg.replicas, len(schedule.skipped)*cfg.replicas, failures, limited, max(0, elapsed-phase.duration).Milliseconds(), after.examined-before.examined, after.lockWaits-before.lockWaits, after.lockWaitMS-before.lockWaitMS, dataProcessResources(t, before, after, first, last, elapsed))
			if !complete {
				t.Fatalf("matrix load interrupted round=%d phase=%s batches=%d overrun=%t", round, phase.name, len(batches), overrun)
			}
			if failures != 0 || limited != 0 || len(schedule.skipped) != 0 || t.Failed() {
				t.Fatal("query matrix did not meet the scheduled load")
			}
		}
	}
}

func TestDataProcessQueryMatrix(t *testing.T) {
	for _, raw := range []string{"postgres://user@localhost:5432/security_data_process_test?sslmode=disable", "postgres://user@127.0.0.1:5432/business?sslmode=disable", "postgres://user@127.0.0.1:5432/security_data_process_test?sslmode=disable&host=localhost"} {
		if matrixPostgresURL(raw) {
			t.Fatal("accepted invalid isolated source")
		}
	}
	if !matrixPostgresURL("postgres://user@127.0.0.1:5432/security_data_process_test?sslmode=disable") {
		t.Fatal("rejected isolated source")
	}
	for _, key := range []string{"", "ROUTING", "CREATE_TIMINGS", "FILE_WAITS", "COMMIT_WAITS"} {
		cfg, err := readDataProcessLoadConfig(func(k string) string {
			if k == "ONTOLOGY_TEST_DATA_PROCESS_DATASET" {
				return "query-matrix"
			}
			if k == "ONTOLOGY_TEST_DATA_PROCESS_"+key {
				if key == "ROUTING" {
					return "rotating"
				}
				return "1"
			}
			return ""
		})
		if (err == nil) != (key == "") || err == nil && !cfg.queryMatrix {
			t.Fatal("unexpected query matrix flag combination")
		}
	}
	start := time.Now()
	samples := []matrixResponse{{start: start, end: start.Add(time.Second), status: 200}, {start: start.Add(time.Millisecond), end: start.Add(time.Second), status: 200}}
	if v, overlap, err := matrixBatch(samples, start); err != nil || !overlap || len(v) != 2 || v[1] != time.Second {
		t.Fatal("concurrent batch measurement")
	}
	samples[1].start = samples[0].end
	if _, overlap, err := matrixBatch(samples, start); err != nil || overlap {
		t.Fatal("serial samples counted as overlapping")
	}
	samples[1].status = 429
	if _, _, err := matrixBatch(samples, start); err == nil {
		t.Fatal("rate limit counted as success")
	}
}
