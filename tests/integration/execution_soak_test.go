package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type executionSoakConfig struct {
	warmup, duration, interval, sample, maxAge time.Duration
	rounds, workers, submissions               int
	workload                                   string
}

func parseExecutionSoak(getenv func(string) string) (executionSoakConfig, error) {
	config := executionSoakConfig{warmup: time.Minute, duration: 30 * time.Minute, interval: time.Second, sample: 10 * time.Second, maxAge: 15 * time.Second, rounds: 3, workers: 2, submissions: 1, workload: "compute"}
	if value := getenv("ONTOLOGY_TEST_SOAK_SUBMISSIONS"); value != "" {
		limit, err := strconv.Atoi(value)
		if err != nil || limit < 1 || limit > 4 {
			return config, fmt.Errorf("invalid soak SUBMISSIONS")
		}
		config.submissions = limit
	}
	if value := getenv("ONTOLOGY_TEST_SOAK_WORKERS"); value != "" {
		workers, err := strconv.Atoi(value)
		if err != nil || !slices.Contains([]int{1, 2, 4, 6, 8}, workers) {
			return config, fmt.Errorf("invalid soak WORKERS")
		}
		config.workers = workers
	}
	if workload := getenv("ONTOLOGY_TEST_SOAK_WORKLOAD"); workload != "" {
		if workload != "compute" && workload != "managed-create" {
			return config, fmt.Errorf("invalid soak WORKLOAD")
		}
		config.workload = workload
	}
	for _, spec := range []struct {
		name     string
		value    *time.Duration
		min, max time.Duration
	}{
		{"WARMUP", &config.warmup, time.Second, 10 * time.Minute}, {"DURATION", &config.duration, 10 * time.Second, time.Hour},
		{"INTERVAL", &config.interval, 100 * time.Millisecond, 10 * time.Second}, {"SAMPLE", &config.sample, time.Second, time.Minute},
		{"MAX_AGE", &config.maxAge, time.Second, time.Minute},
	} {
		value := getenv("ONTOLOGY_TEST_SOAK_" + spec.name)
		if value == "" {
			continue
		}
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed < spec.min || parsed > spec.max {
			return config, fmt.Errorf("invalid soak %s", spec.name)
		}
		*spec.value = parsed
	}
	if value := getenv("ONTOLOGY_TEST_SOAK_ROUNDS"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > 5 {
			return config, fmt.Errorf("invalid soak ROUNDS")
		}
		config.rounds = parsed
	}
	if config.sample*3 >= config.duration || config.duration/config.interval < 10 || config.warmup/config.interval < 1 {
		return config, fmt.Errorf("soak window is too short for sampling or offered load")
	}
	return config, nil
}

func executionSoakBudget() (time.Duration, error) {
	if os.Getenv("ONTOLOGY_TEST_WORKER_SOAK") != "1" {
		return 0, nil
	}
	if err := validateSoakExecutionDSN(os.Getenv("ONTOLOGY_TEST_EXECUTION_DSN")); err != nil {
		return 0, err
	}
	for name, prefix := range map[string]string{"METADATA": "security_soak_metadata_", "DATA": "security_soak_data_"} {
		if err := validateSoakDatabaseDSN(os.Getenv("ONTOLOGY_TEST_"+name+"_DSN"), prefix); err != nil {
			return 0, err
		}
	}
	config, err := parseExecutionSoak(os.Getenv)
	return time.Duration(config.rounds)*(config.warmup+config.duration+2*time.Minute) + time.Minute, err
}

func validateSoakExecutionDSN(dsn string) error {
	return validateSoakDatabaseDSN(dsn, "security_soak_execution_")
}

func validateSoakDatabaseDSN(dsn, prefix string) error {
	config, err := mysql.ParseDSN(dsn)
	if err != nil || config.Net != "tcp" || !strings.HasPrefix(config.DBName, prefix) {
		return fmt.Errorf("soak requires its own %s database; never share service stores or a Worker queue", prefix)
	}
	host, _, err := net.SplitHostPort(config.Addr)
	if err != nil || host != "127.0.0.1" {
		return fmt.Errorf("soak requires an explicit loopback database")
	}
	return nil
}

func TestExecutionSoakConfiguration(t *testing.T) {
	for _, database := range []string{"validation", "ontology_execution", "security_auth_execution_case"} {
		if validateSoakExecutionDSN("tester@tcp(127.0.0.1:3306)/"+database) == nil {
			t.Fatal("accepted a shared execution database")
		}
	}
	if validateSoakExecutionDSN("tester@tcp(127.0.0.1:3306)/security_soak_execution_case") != nil {
		t.Fatal("rejected isolated soak database")
	}
	for _, dsn := range []string{"tester@tcp(192.0.2.1:3306)/security_soak_execution_case", "tester@unix(/tmp/test.sock)/security_soak_execution_case"} {
		if validateSoakExecutionDSN(dsn) == nil {
			t.Fatal("accepted a non-loopback soak database")
		}
	}
	config, err := parseExecutionSoak(func(string) string { return "" })
	if err != nil || config.rounds != 3 || config.duration != 30*time.Minute || config.workload != "compute" || config.workers != 2 || config.submissions != 1 {
		t.Fatal("invalid default soak")
	}
	config, err = parseExecutionSoak(func(key string) string {
		if key == "ONTOLOGY_TEST_SOAK_WORKLOAD" {
			return "managed-create"
		}
		return ""
	})
	if err != nil || config.workload != "managed-create" {
		t.Fatal("invalid managed create soak")
	}
	for _, pair := range []struct{ key, value string }{{"DURATION", "0s"}, {"DURATION", "2h"}, {"DURATION", "bad"}, {"WARMUP", "0s"}, {"INTERVAL", "0s"}, {"INTERVAL", "24h"}, {"SAMPLE", "0s"}, {"ROUNDS", "0"}, {"ROUNDS", "6"}, {"MAX_AGE", "0s"}, {"WORKLOAD", "unknown"}, {"SUBMISSIONS", "0"}, {"SUBMISSIONS", "-1"}, {"SUBMISSIONS", "5"}, {"SUBMISSIONS", "bad"}} {
		if _, err := parseExecutionSoak(func(key string) string {
			if key == "ONTOLOGY_TEST_SOAK_"+pair.key {
				return pair.value
			}
			return ""
		}); err == nil {
			t.Fatalf("accepted invalid %s", pair.key)
		}
	}
	if _, err := parseExecutionSoak(func(key string) string {
		switch key {
		case "ONTOLOGY_TEST_SOAK_DURATION":
			return "15s"
		case "ONTOLOGY_TEST_SOAK_SAMPLE":
			return "5s"
		}
		return ""
	}); err == nil {
		t.Fatal("accepted insufficient sample window")
	}
}

type soakJob struct {
	id, key string
	size    int
	tenant  int
	request c.InvocationRequest
}

// The gate compares equal-size windows. Compare sums before rounding:
// 21/9 > 12/9 + 1 in float64, although the exact difference is one.
func soakQueueGrowth(samples []soakSample) (head, tail float64, grew bool) {
	n := len(samples) / 3
	first, last := 0, 0
	for i := 0; i < n; i++ {
		first += samples[i].queued
		last += samples[len(samples)-1-i].queued
	}
	return float64(first) / float64(n), float64(last) / float64(n), last-first > n
}

func TestExecutionSoakQueueGrowthBoundary(t *testing.T) {
	samples := make([]soakSample, 29)
	samples[0].queued = 12
	samples[9].queued = 100
	samples[19].queued = 100
	for _, total := range []int{20, 21, 22} {
		samples[28].queued = total
		first, last, grew := soakQueueGrowth(samples)
		if first != 12.0/9 || last != float64(total)/9 || grew != (total > 21) {
			t.Fatalf("last total %d: first=%v last=%v grew=%t", total, first, last, grew)
		}
	}
}

type soakSample struct {
	queued, jobRunning, committing, succeeded, failed int
	oldest                                            time.Duration
	oldestStatus                                      string
}

// Keep the original running and max_running series comparable across runs.
func (s soakSample) running() int { return s.jobRunning + s.committing }

// Match the per-tenant admission count, including writes awaiting commit.
func (s soakSample) pending() int { return s.queued + s.running() }

func (s *soakSample) addStatus(status string, count int, oldest string) error {
	switch status {
	case "queued":
		s.queued += count
	case "job_running":
		s.jobRunning += count
	case "committing":
		s.committing += count
	case "succeeded":
		s.succeeded += count
		return nil
	default:
		s.failed += count
		return nil
	}
	created, err := time.Parse(time.RFC3339Nano, oldest)
	if err != nil {
		return err
	}
	if age := time.Since(created); age > s.oldest {
		s.oldest, s.oldestStatus = age, status
	}
	return nil
}

type soakSnapshot struct {
	at      time.Duration
	tenants [2]soakSample
}

// The first interval starts at the measured window's zero counts. Use the
// actual time between observations, since a database read can delay a sample.
func (s soakSnapshot) intervalMetrics(previous soakSnapshot) string {
	seconds := (s.at - previous.at).Seconds()
	hot := s.tenants[0].succeeded - previous.tenants[0].succeeded
	light := s.tenants[1].succeeded - previous.tenants[1].succeeded
	if seconds <= 0 || hot < 0 || light < 0 {
		return "interval_completed_per_s=unavailable tenant_interval_completed_per_s=unavailable"
	}
	return fmt.Sprintf("interval_s=%.3f interval_completed_per_s=%.3f tenant_interval_completed_per_s=[%.3f %.3f]",
		seconds, float64(hot+light)/seconds, float64(hot)/seconds, float64(light)/seconds)
}

func (s soakSnapshot) sampleMetrics(previous soakSnapshot, offered, limited [2]int) (soakSample, string) {
	var total soakSample
	for _, tenant := range s.tenants {
		total.queued += tenant.queued
		total.jobRunning += tenant.jobRunning
		total.committing += tenant.committing
		total.succeeded += tenant.succeeded
		total.failed += tenant.failed
		total.oldest = max(total.oldest, tenant.oldest)
	}
	hot, light := s.tenants[0], s.tenants[1]
	return total, fmt.Sprintf("elapsed_s=%.1f offered=%v limited=%v queued=%d running=%d completed=%d failed=%d oldest_ms=%d tenant_queued=[%d %d] tenant_completed=[%d %d] "+
		"job_running=%d committing=%d tenant_job_running=[%d %d] tenant_committing=[%d %d] tenant_pending=[%d %d] oldest_status=[%s %s] %s",
		s.at.Seconds(), offered, limited, total.queued, total.running(), total.succeeded, total.failed, total.oldest.Milliseconds(),
		hot.queued, light.queued, hot.succeeded, light.succeeded, total.jobRunning, total.committing,
		hot.jobRunning, light.jobRunning, hot.committing, light.committing, hot.pending(), light.pending(), hot.oldestStatus, light.oldestStatus, s.intervalMetrics(previous))
}

type soakTimings struct {
	queueMS, claimToFinishMS, finishMS []int64
}

func (m *soakTimings) record(created, claimed, finished time.Time) {
	m.queueMS = append(m.queueMS, claimed.Sub(created).Milliseconds())
	m.claimToFinishMS = append(m.claimToFinishMS, finished.Sub(claimed).Milliseconds())
	m.finishMS = append(m.finishMS, finished.Sub(created).Milliseconds())
}

func soakClaimMetrics(values []int64) string {
	if len(values) == 0 {
		return "claim_to_finish_count=0"
	}
	var sum int64
	for _, ms := range values {
		sum += ms
	}
	return fmt.Sprintf("claim_to_finish_count=%d claim_to_finish_mean_ms=%.3f claim_to_finish_P95_ms=%d claim_to_finish_P99_ms=%d",
		len(values), float64(sum)/float64(len(values)), soakPercentile(values, 95), soakPercentile(values, 99))
}

type soakWorkload struct {
	definition c.Definition
	callable   *c.Callable
	schema     c.Definition
}

func prepareManagedCreateSoak(admin *executionHTTP, meta *httptest.Server, template c.Definition) soakWorkload {
	schema := publishExecutionDefinition(admin, meta.URL, template.CategoryID, template.GroupID, c.Definition{
		Kind: c.KindSchema, Name: "后台长测记录", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{Name: "任务键", DataType: "string", Required: true},
			{Name: "字符数", DataType: "int64", Required: true},
		}},
	}).Definition
	token, count := schema.Schema.Properties[0].ID, schema.Schema.Properties[1].ID
	callable := executionLengthFunction().Function
	callable.SideEffects = "dataWrite"
	callable.DataWrite = []c.DataWriteCapability{{SchemaID: schema.ID, Operations: []string{"create"}, FieldBindings: map[string]string{token: token, count: count}}}
	callable.Input = append(callable.Input, c.Property{Name: "任务键", DataType: "string", Required: true})
	callable.Runtime.Source = fmt.Sprintf("def main(inputs, ctx):\n    count = str(len(inputs['正文']))\n    ctx.data.create(%q, {%q: inputs['任务键'], %q: count}, 'row')\n    return {'字符数': count}\n", schema.ID, token, count)
	action := publishExecutionDefinition(admin, meta.URL, template.CategoryID, template.GroupID, c.Definition{
		Kind: c.KindAction, Name: "后台长测写入", Action: callable,
	}).Definition
	return soakWorkload{definition: action, callable: action.Action, schema: schema}
}

func (workload soakWorkload) request(size int, key string) c.InvocationRequest {
	input := map[string]json.RawMessage{workload.callable.Input[0].ID: raw(strings.Repeat("甲", size))}
	if workload.schema.ID != "" {
		input[workload.callable.Input[1].ID] = raw(key)
	}
	return c.InvocationRequest{DefinitionID: workload.definition.ID, Async: true, Input: input}
}

func verifySoakRows(client *executionHTTP, dataURL string, schema c.Definition, tenant int, jobs []soakJob) int {
	client.t.Helper()
	token, count := schema.Schema.Properties[0].ID, schema.Schema.Properties[1].ID
	expected := map[string]string{}
	for _, job := range jobs {
		if job.tenant == tenant {
			expected[strconv.Quote(job.key)] = strconv.Quote(strconv.Itoa(job.size))
		}
	}
	query := c.QuerySpec{From: c.Source{SchemaID: schema.ID}, Select: []string{token, count}, Page: c.Page{Limit: 100}}
	verified := 0
	for {
		var result c.QueryResult
		client.request("POST", dataURL+"/data/query", query, nil, 200, &result)
		for _, row := range result.Data {
			key := string(row.Values[token])
			value, found := expected[key]
			if !found || row.SchemaID != schema.ID || string(row.Values[count]) != value {
				client.t.Fatal("soak found an unexpected, duplicate or incorrect managed record")
			}
			delete(expected, key)
			verified++
		}
		if !result.HasMore {
			break
		}
		if len(result.Data) == 0 || result.NextCursor == "" || result.NextCursor == query.Page.Cursor {
			client.t.Fatal("soak managed record pagination did not advance")
		}
		query.Page.Cursor = result.NextCursor
	}
	if len(expected) != 0 {
		client.t.Fatalf("soak missing %d managed records", len(expected))
	}
	return verified
}

func executionSoakSnapshot(t *testing.T, db *sql.DB, tenants [2]string, since time.Time) ([2]soakSample, error) {
	var result [2]soakSample
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT tenant_id,status,COUNT(*),MIN(job_created) FROM af_execution_invocations
		WHERE tenant_id IN (?,?) AND job_created>=? GROUP BY tenant_id,status`, tenants[0], tenants[1], since.UTC().Format("2006-01-02T15:04:05.000000000Z"))
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var tenant, status string
		var count int
		var oldest string
		if err := rows.Scan(&tenant, &status, &count, &oldest); err != nil {
			return result, err
		}
		index := 0
		if tenant == tenants[1] {
			index = 1
		} else if tenant != tenants[0] {
			return result, fmt.Errorf("snapshot tenant mismatch")
		}
		if err := result[index].addStatus(status, count, oldest); err != nil {
			return result, err
		}
	}
	return result, rows.Err()
}

func waitForSoakDrain(t *testing.T, db *sql.DB, tenants [2]string, since time.Time, jobs []soakJob, maxAge time.Duration) {
	t.Helper()
	var expected [2]int
	for _, job := range jobs {
		expected[job.tenant]++
	}
	deadline := time.Now().Add(maxAge)
	for {
		snapshot, err := executionSoakSnapshot(t, db, tenants, since)
		if err != nil {
			t.Fatal("soak drain snapshot failed")
		}
		var completed [2]int
		for index, tenant := range snapshot {
			if tenant.failed != 0 || tenant.oldest > maxAge {
				t.Fatalf("soak lost stability while draining: tenant=%d failed=%d oldest=%v budget=%v oldest_status=%s queued=%d running=%d committing=%d", index, tenant.failed, tenant.oldest, maxAge, tenant.oldestStatus, tenant.queued, tenant.jobRunning, tenant.committing)
			}
			completed[index] = tenant.succeeded
		}
		if completed == expected {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("soak did not drain before the age budget: completed=%v expected=%v", completed, expected)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func soakPercentile(values []int64, p int) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]int64(nil), values...)
	slices.Sort(sorted)
	return sorted[(p*len(sorted)+99)/100-1]
}

func startSoakWorkers(count int, start func(io.Writer) func()) ([]bytes.Buffer, func()) {
	logs := make([]bytes.Buffer, count)
	stops := make([]func(), count)
	for i := range logs {
		stops[i] = start(&logs[i])
	}
	return logs, sync.OnceFunc(func() {
		for _, stop := range stops {
			stop()
		}
	})
}

func TestExecutionSoakWorkerCounts(t *testing.T) {
	for _, count := range []int{-1, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9} {
		cfg, err := parseExecutionSoak(func(key string) string {
			if key == "ONTOLOGY_TEST_SOAK_WORKERS" {
				return strconv.Itoa(count)
			}
			return ""
		})
		if count != 1 && count != 2 && count != 4 && count != 6 && count != 8 {
			if err == nil {
				t.Fatalf("invalid count accepted: %d", count)
			}
			continue
		}
		if err != nil || cfg.workers != count {
			t.Fatalf("invalid selection for %d: %v", count, err)
		}
		started, stopped := 0, 0
		logs, stop := startSoakWorkers(cfg.workers, func(log io.Writer) func() {
			started++
			return func() {
				stopped++
				fmt.Fprintf(log, "execution job claimed attempt=1 queue_age_ms=%d\n", stopped)
			}
		})
		stop()
		stop()
		ages, claims := workerQueueSamples(t, logs, count)
		if started != count || stopped != count || len(claims) != count || ages[count-1] != count {
			t.Fatalf("worker population mismatch: started=%d stopped=%d claims=%v", started, stopped, claims)
		}
	}
}

func verifyExecutionSoak(t *testing.T, db *sql.DB, hot, light *executionHTTP, path string, hotFn, lightFn c.Definition, apiPID int, launch func(io.Writer) (int, func()), newSession func() *executionHTTP, meta, data *httptest.Server) {
	t.Helper()
	config, err := parseExecutionSoak(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	clients := [2]*executionHTTP{hot, light}
	workloads := [2]soakWorkload{{definition: hotFn, callable: hotFn.Function}, {definition: lightFn, callable: lightFn.Function}}
	tenants := [2]string{hotFn.TenantID, lightFn.TenantID}
	if config.workload == "managed-create" {
		for index, client := range clients {
			setup := *client
			setup.client = meta.Client()
			workloads[index] = prepareManagedCreateSoak(&setup, meta, workloads[index].definition)
		}
	}
	t.Logf("soak_workload=%s workers=%d slots_per_worker=1", config.workload, config.workers)
	t.Logf("soak_local_engine=%t soak_engine_create=%t", os.Getenv("ONTOLOGY_EXECUTION_LOCAL_DOCKER_HOST") != "", os.Getenv("ONTOLOGY_EXECUTION_LOCAL_DOCKER_CREATE") == "1")
	// Independently verify a newly accepted original session cannot be replaced
	// by the admin's still-valid session when a Worker resumes the queued job.
	probe := newSession()
	probe.t = t
	throughAPI := *probe
	throughAPI.client = hot.client
	var queued c.Invocation
	probeKey := c.NewID()
	throughAPI.request("POST", path, workloads[0].request(2, probeKey), map[string]string{"Idempotency-Key": probeKey}, 202, &queued)
	probe.request("POST", meta.URL+"/metadata/auth/logout", nil, nil, 204, nil)
	throughAPI.request("GET", path+"/"+queued.ID, nil, nil, 401, nil)
	_, stopProbe := startSoakWorkers(config.workers, func(log io.Writer) func() { _, stop := launch(log); return stop })
	rejected := waitForJobHTTP(t, hot, path+"/"+queued.ID)
	stopProbe()
	if rejected.Status != "failed" || rejected.Error == nil || rejected.Error.Code != "authorization_or_definition_changed" || len(rejected.Output) != 0 || rejected.Transaction != nil {
		t.Fatal("soak worker accepted revoked original session")
	}
	t.Log("soak_session_probe=passed revoked original session rejected by independent workers")
	var verifiedJobs []soakJob
	for round := 1; round <= config.rounds; round++ {
		resources := soakResourceWindow{pids: []int{apiPID}}
		logs, stopWorkers := startSoakWorkers(config.workers, func(log io.Writer) func() {
			pid, stop := launch(log)
			resources.pids = append(resources.pids, pid)
			return stop
		})
		// Only read stderr after the processes and their log writers exit.
		// Cleanup also covers a drained window rejected by a stability gate.
		expectedFirstSuccess := -1
		stopAndReport := sync.OnceFunc(func() {
			finishSoakWorkers(t, stopWorkers, logs, config.workload, round, expectedFirstSuccess)
		})
		t.Cleanup(func() {
			stopAndReport()
			if !t.Failed() {
				return
			}
			for worker := range logs {
				var evidence []string
				for _, line := range strings.Split(logs[worker].String(), "\n") {
					if match := soakWorkerEvidence.FindStringSubmatch(line); match != nil {
						evidence = append(evidence, match[1])
					}
				}
				for _, line := range evidence[max(0, len(evidence)-12):] {
					t.Logf("soak_failure_worker=%d %s", worker, line)
				}
			}
			evidenceCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			rows, err := db.QueryContext(evidenceCtx, `SELECT status,
				COALESCE(JSON_UNQUOTE(JSON_EXTRACT(record_json,'$.invocation.attempt')),'0'),
				COALESCE(JSON_UNQUOTE(JSON_EXTRACT(record_json,'$.invocation.error.code')),''),COUNT(*)
				FROM af_execution_invocations WHERE tenant_id IN (?,?) GROUP BY 1,2,3`, tenants[0], tenants[1])
			if err != nil {
				t.Logf("soak_failure_evidence_unavailable type=%T", err)
				return
			}
			defer rows.Close()
			for rows.Next() {
				var status, attempt, code string
				var count int
				if rows.Scan(&status, &attempt, &code, &count) == nil {
					t.Logf("soak_failure_status=%s attempt=%s code=%s count=%d", status, attempt, code, count)
				}
			}
		})
		jobs := []soakJob{}
		seen := map[string]bool{}
		var counters sync.Mutex
		var offered, limited [2]int
		var postMS [2][]int64
		var slow []soakPostTrace
		var slowCount int
		submit := func(sequence int, measure bool) error {
			index := soakTenant(sequence)
			size := 1 + sequence%113
			key := c.NewID()
			request := workloads[index].request(size, key)
			var response struct {
				c.Invocation
				Code string
			}
			sent := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			trace := newSoakPostTrace(sent)
			_, status, err := clients[index].doRequest(trace.context(ctx), "POST", path, request, map[string]string{"Idempotency-Key": key}, &response, 202, 429)
			if err != nil {
				return fmt.Errorf("soak submit sequence=%d status=%d error_type=%T", sequence, status, err)
			}
			elapsed := time.Since(sent)
			counters.Lock()
			defer counters.Unlock()
			if elapsed >= config.interval {
				slowCount++
				if len(slow) < 32 {
					slow = append(slow, trace.finish(sequence, status, elapsed))
				}
			}
			if measure {
				offered[index]++
				if status == 429 {
					limited[index]++
				}
				postMS[index] = append(postMS[index], elapsed.Milliseconds())
			}
			if status == 429 {
				if response.Code != "job_queue_full" {
					return fmt.Errorf("unexpected soak rejection")
				}
				return nil
			}
			if response.ID == "" || seen[response.ID] || response.Status != "queued" {
				return fmt.Errorf("soak duplicate or invalid admission")
			}
			seen[response.ID] = true
			jobs = append(jobs, soakJob{id: response.ID, key: key, size: size, tenant: index, request: request})
			return nil
		}
		warmupJobs := 0
		phase := func(duration time.Duration, measure bool) ([]soakSample, time.Duration, time.Time) {
			startAt := time.Now()
			name := "warmup"
			var result []soakSample
			var snapshot func() error
			if measure {
				name = "measured"
				var previous soakSnapshot
				snapshot = func() error {
					data, err := executionSoakSnapshot(t, db, tenants, startAt)
					if err != nil {
						return fmt.Errorf("soak snapshot failed")
					}
					current := soakSnapshot{at: time.Since(startAt), tenants: data}
					if err := resources.sample(t.Context(), db); err != nil {
						return err
					}
					counters.Lock()
					submitted, rejected := offered, limited
					counters.Unlock()
					combined, metrics := current.sampleMetrics(previous, submitted, rejected)
					result = append(result, combined)
					t.Logf("soak round=%d %s", round, metrics)
					previous = current
					return soakStabilityError(combined, config.maxAge)
				}
			}
			run, err := runParallelSoak(t.Context(), duration, config.interval, config.sample, config.submissions, func(sequence int) error { return submit(sequence, measure) }, snapshot)
			run.report(t, round, name, config.sample, err == nil)
			t.Logf("soak_submit_slow round=%d phase=%s count=%d omitted=%d", round, name, slowCount, slowCount-len(slow))
			for _, tr := range slow {
				t.Logf("soak_submit_trace round=%d phase=%s %s", round, name, tr)
			}
			slow = nil
			slowCount = 0
			if err != nil {
				if measure {
					// A partial window has no drain or receipt evidence. Keep it
					// distinct from a complete, drained resource measurement.
					t.Logf("soak_partial_admissions round=%d offered=%v accepted=%d limited=%v", round, offered, len(jobs)-warmupJobs, limited)
					resources.reportPartial(t, db, round)
				}
				t.Fatal(err)
			}
			if measure && run.sent != offered {
				t.Fatal("soak schedule does not match HTTP submissions")
			}
			return result, run.elapsed, run.ended
		}
		repeated, overAge := 0, 0
		var longestAge time.Duration
		verifyJobs := func(jobs []soakJob) [2]soakTimings {
			var timings [2]soakTimings
			for index, job := range jobs {
				var result c.Invocation
				clients[job.tenant].request("GET", path+"/"+job.id, nil, nil, 200, &result)
				workload := workloads[job.tenant]
				if result.Status != "succeeded" || result.Attempt < 1 || result.ID != job.id || result.DefinitionID != workload.definition.ID || len(result.Output) != 1 || string(result.Output[workload.callable.Output[0].ID]) != strconv.Quote(strconv.Itoa(job.size)) {
					t.Fatal("soak task result mismatch or invalid attempt")
				}
				if workload.schema.ID != "" && (result.Transaction == nil || result.Transaction.Status != "committed" || !result.Transaction.Committed || result.Transaction.OperationCount != 1) {
					t.Fatal("soak task is missing its committed record receipt")
				}
				created, e1 := time.Parse(time.RFC3339Nano, result.CreatedAt)
				claimed, e2 := time.Parse(time.RFC3339Nano, result.FirstClaimedAt)
				finished, e3 := time.Parse(time.RFC3339Nano, result.FinishedAt)
				if e1 != nil || e2 != nil || e3 != nil || claimed.Before(created) || finished.Before(claimed) {
					t.Fatal("invalid soak timeline")
				}
				// Finish checking drained results before rejecting the window, so
				// isolated age spikes between samples do not hide the distribution.
				age := finished.Sub(created)
				if age > config.maxAge {
					overAge++
					longestAge = max(longestAge, age)
					if overAge <= 16 {
						t.Logf("soak_over_age round=%d admitted_index=%d tenant=%d attempt=%d queue_ms=%d age_ms=%d", round, index, job.tenant, result.Attempt, claimed.Sub(created).Milliseconds(), age.Milliseconds())
					}
				}
				if result.Attempt != 1 {
					repeated++
					if repeated <= 16 {
						t.Logf("soak_repeated round=%d admitted_index=%d tenant=%d attempt=%d queue_ms=%d age_ms=%d", round, index, job.tenant, result.Attempt, claimed.Sub(created).Milliseconds(), finished.Sub(created).Milliseconds())
					}
				}
				timings[job.tenant].record(created, claimed, finished)
			}
			return timings
		}
		warmupStarted := time.Now()
		phase(config.warmup, false)
		warmupJobs = len(jobs)
		waitForSoakDrain(t, db, tenants, warmupStarted, jobs, config.maxAge)
		verifyJobs(jobs)
		if overAge > 0 {
			t.Fatalf("soak warmup exceeded its age budget between samples: count=%d max=%v budget=%v", overAge, longestAge, config.maxAge)
		}
		if repeated > 0 {
			t.Fatalf("soak warmup required repeated attempts: %d", repeated)
		}
		t.Logf("soak round=%d warmup_s=%.1f warmup_completed=%d measured_s=%.1f interval_ms=%d sample_s=%.1f", round, config.warmup.Seconds(), warmupJobs, config.duration.Seconds(), config.interval.Milliseconds(), config.sample.Seconds())
		if err := resources.begin(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		measuredStarted := time.Now()
		samples, offerDuration, offeringEnded := phase(config.duration, true)
		measuredJobs := jobs[warmupJobs:]
		t.Logf("soak_admissions round=%d offered=%v accepted=%d limited=%v", round, offered, len(measuredJobs), limited)
		waitForSoakDrain(t, db, tenants, measuredStarted, measuredJobs, config.maxAge)
		drain := time.Since(offeringEnded)
		resources.report(t, db, round)
		timings := verifyJobs(measuredJobs)
		// Preserve evidence after all admitted results have been checked, even
		// if the rate, limits or backlog gate below rejects this window.
		allClaimMS := slices.Concat(timings[0].claimToFinishMS, timings[1].claimToFinishMS)
		expectedFirstSuccess = warmupJobs + len(allClaimMS) - repeated
		t.Logf("soak_window round=%d offered=%v accepted=%d limited=%v verified=%d actual_offers_per_s=%.3f drain_s=%.2f %s", round, offered, len(measuredJobs), limited, len(allClaimMS), float64(offered[0]+offered[1])/offerDuration.Seconds(), drain.Seconds(), soakClaimMetrics(allClaimMS))
		for index, tenant := range timings {
			if len(tenant.queueMS) == 0 {
				continue
			}
			t.Logf("soak_median round=%d tenant=%d post_ms=%d queue_ms=%d claim_to_finish_ms=%d e2e_ms=%d", round, index, soakPercentile(postMS[index], 50), soakPercentile(tenant.queueMS, 50), soakPercentile(tenant.claimToFinishMS, 50), soakPercentile(tenant.finishMS, 50))
			t.Logf("soak_result round=%d tenant=%d offered=%d accepted=%d limited=%d post_P95_ms=%d post_P99_ms=%d queue_P95_ms=%d queue_P99_ms=%d e2e_P95_ms=%d e2e_P99_ms=%d %s",
				round, index, offered[index], len(tenant.queueMS), limited[index], soakPercentile(postMS[index], 95), soakPercentile(postMS[index], 99),
				soakPercentile(tenant.queueMS, 95), soakPercentile(tenant.queueMS, 99), soakPercentile(tenant.finishMS, 95), soakPercentile(tenant.finishMS, 99), soakClaimMetrics(tenant.claimToFinishMS))
		}
		// Once all admitted tasks have drained, verify business rows even if
		// the rate, age, retry or queue gate rejects this window. Idempotent
		// replay on successful windows is still checked before reading rows.
		checkRows := func() {
			stopAndReport()
			if config.workload != "managed-create" {
				return
			}
			verifiedJobs = append(verifiedJobs, jobs...)
			var records [2]int
			for index, client := range clients {
				reader := *client
				reader.client = data.Client()
				records[index] = verifySoakRows(&reader, data.URL, workloads[index].schema, index, verifiedJobs)
			}
			t.Logf("soak_managed_records round=%d cumulative_records=%v", round, records)
		}
		if overAge > 0 {
			checkRows()
			t.Fatalf("soak task exceeded its age budget between samples: count=%d max=%v budget=%v repeated=%d limited=%v", overAge, longestAge, config.maxAge, repeated, limited)
		}
		if repeated > 0 {
			checkRows()
			t.Fatalf("soak measured window required repeated attempts: %d", repeated)
		}
		if limited[0]+limited[1] > 0 {
			checkRows()
			t.Fatalf("soak rejected by job queue limits: limited=%v", limited)
		}
		if len(samples) < 3 || len(measuredJobs) < 5 {
			checkRows()
			t.Fatal("soak insufficient samples")
		}
		expectedOffers := float64(offerDuration) / float64(config.interval)
		if float64(offered[0]+offered[1]) < expectedOffers*0.95 {
			checkRows()
			t.Fatal("soak did not reach the configured arrival rate; choose and report a lower target explicitly")
		}
		head, tail, grew := soakQueueGrowth(samples)
		if grew {
			checkRows()
			t.Fatalf("soak queue grew: first_mean=%.2f last_mean=%.2f", head, tail)
		}
		if len(timings[0].queueMS) == 0 || len(timings[1].queueMS) == 0 {
			checkRows()
			t.Fatal("soak tenant received no measured work")
		}
		// Each tenant's original request can still be replayed only as the same
		// evidence after the window; a different tenant never gains that result.
		for index, client := range clients {
			var replay c.Invocation
			var selected soakJob
			for _, job := range measuredJobs {
				if job.tenant == index {
					selected = job
					break
				}
			}
			client.request("POST", path, selected.request, map[string]string{"Idempotency-Key": selected.key}, 200, &replay)
			if replay.ID != selected.id || replay.Attempt != 1 {
				t.Fatal("soak replay duplicated work")
			}
			clients[1-index].request("GET", path+"/"+selected.id, nil, nil, 404, nil)
		}
		checkRows()
		var replacements int
		for i := range logs {
			replacements += bytes.Count(logs[i].Bytes(), []byte("execution Python startup stalled before input; replacing cleaned container once"))
		}
		t.Logf("soak_python_startup round=%d replacements=%d", round, replacements)
		_, claims := workerQueueSamples(t, logs, len(jobs))
		snapshot, err := executionSoakSnapshot(t, db, tenants, measuredStarted)
		if err != nil {
			t.Fatal("soak final snapshot failed")
		}
		for index, tenant := range snapshot {
			if tenant.pending() != 0 || tenant.failed != 0 || tenant.succeeded != len(timings[index].queueMS) {
				t.Fatal("soak did not drain to the expected set of completed tasks")
			}
		}
		var maxQueued, maxRunning int
		var maxOldest time.Duration
		for _, sample := range samples {
			maxQueued = max(maxQueued, sample.queued)
			maxRunning = max(maxRunning, sample.running())
			maxOldest = max(maxOldest, sample.oldest)
		}
		t.Logf("soak_round_complete round=%d offered_s=%.2f actual_offers_per_s=%.3f measured_completed=%d warmup_completed=%d worker_claims=%v drain_s=%.2f first_queue_mean=%.2f last_queue_mean=%.2f max_queued=%d max_running=%d max_oldest_ms=%d", round, offerDuration.Seconds(), float64(offered[0]+offered[1])/offerDuration.Seconds(), len(measuredJobs), warmupJobs, claims, drain.Seconds(), head, tail, maxQueued, maxRunning, maxOldest.Milliseconds())
	}
}
