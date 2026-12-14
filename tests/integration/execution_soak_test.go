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
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type executionSoakConfig struct {
	warmup, duration, interval, sample, maxAge time.Duration
	rounds                                     int
}

func parseExecutionSoak(getenv func(string) string) (executionSoakConfig, error) {
	config := executionSoakConfig{warmup: time.Minute, duration: 30 * time.Minute, interval: time.Second, sample: 10 * time.Second, maxAge: 15 * time.Second, rounds: 3}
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
	if config.sample > config.duration/3 || config.duration/config.interval < 10 || config.warmup/config.interval < 1 {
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
	if err != nil || config.rounds != 3 || config.duration != 30*time.Minute {
		t.Fatal("invalid default soak")
	}
	for _, pair := range []struct{ key, value string }{{"DURATION", "0s"}, {"DURATION", "2h"}, {"DURATION", "bad"}, {"WARMUP", "0s"}, {"INTERVAL", "0s"}, {"INTERVAL", "24h"}, {"SAMPLE", "0s"}, {"ROUNDS", "0"}, {"ROUNDS", "6"}, {"MAX_AGE", "0s"}} {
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
			return "10s"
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
type soakSample struct {
	at                                 time.Duration
	queued, running, succeeded, failed int
	oldest                             time.Duration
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
		switch status {
		case "queued":
			result[index].queued += count
		case "job_running":
			result[index].running += count
		case "succeeded":
			result[index].succeeded += count
		default:
			result[index].failed += count
		}
		if status == "queued" || status == "job_running" {
			created, err := time.Parse(time.RFC3339Nano, oldest)
			if err != nil {
				return result, err
			}
			result[index].oldest = max(result[index].oldest, time.Since(created))
		}
	}
	return result, rows.Err()
}

func soakPercentile(values []int64, p int) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]int64(nil), values...)
	slices.Sort(sorted)
	return sorted[(p*len(sorted)+99)/100-1]
}

func verifyExecutionSoak(t *testing.T, db *sql.DB, hot, light *executionHTTP, path string, hotFn, lightFn c.Definition, start func(io.Writer) func(), newSession func() *executionHTTP, meta *httptest.Server) {
	t.Helper()
	config, err := parseExecutionSoak(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	clients := [2]*executionHTTP{hot, light}
	definitions := [2]c.Definition{hotFn, lightFn}
	tenants := [2]string{hotFn.TenantID, lightFn.TenantID}
	// Independently verify a newly accepted original session cannot be replaced
	// by the admin's still-valid session when a Worker resumes the queued job.
	probe := newSession()
	probe.t = t
	throughAPI := *probe
	throughAPI.client = hot.client
	var queued c.Invocation
	throughAPI.request("POST", path, c.InvocationRequest{DefinitionID: hotFn.ID, Async: true, Input: map[string]json.RawMessage{hotFn.Function.Input[0].ID: raw("撤权")}}, map[string]string{"Idempotency-Key": c.NewID()}, 202, &queued)
	probe.request("POST", meta.URL+"/metadata/auth/logout", nil, nil, 204, nil)
	throughAPI.request("GET", path+"/"+queued.ID, nil, nil, 401, nil)
	stopProbeA, stopProbeB := start(io.Discard), start(io.Discard)
	rejected := waitForJobHTTP(t, hot, path+"/"+queued.ID)
	stopProbeA()
	stopProbeB()
	if rejected.Status != "failed" || rejected.Error == nil || rejected.Error.Code != "authorization_or_definition_changed" || len(rejected.Output) != 0 {
		t.Fatal("soak worker accepted revoked original session")
	}
	t.Log("soak_session_probe=passed revoked original session rejected before computation; two real worker processes")
	for round := 1; round <= config.rounds; round++ {
		var logs [2]bytes.Buffer
		stopA, stopB := start(&logs[0]), start(&logs[1])
		t.Cleanup(func() {
			stopA()
			stopB()
			if !t.Failed() {
				return
			}
			for worker := range logs {
				var evidence []string
				for _, line := range strings.Split(logs[worker].String(), "\n") {
					if strings.Contains(line, "execution job ") {
						evidence = append(evidence, line)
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
		var offered, limited [2]int
		var postMS [2][]int64
		submit := func(sequence int, measure bool) {
			index := 0
			if sequence%10 == 0 {
				index = 1
			}
			size := 1 + sequence%113
			request := c.InvocationRequest{DefinitionID: definitions[index].ID, Async: true, Input: map[string]json.RawMessage{definitions[index].Function.Input[0].ID: raw(strings.Repeat("甲", size))}}
			key := c.NewID()
			var response struct {
				c.Invocation
				Code string
			}
			sent := time.Now()
			_, status := clients[index].requestStatus("POST", path, request, map[string]string{"Idempotency-Key": key}, &response, 202, 429)
			if measure {
				offered[index]++
				postMS[index] = append(postMS[index], time.Since(sent).Milliseconds())
			}
			if status == 429 {
				if response.Code != "job_queue_full" {
					t.Fatal("unexpected soak rejection")
				}
				if measure {
					limited[index]++
				}
				return
			}
			if response.ID == "" || seen[response.ID] || response.Status != "queued" {
				t.Fatal("soak duplicate or invalid admission")
			}
			seen[response.ID] = true
			jobs = append(jobs, soakJob{id: response.ID, key: key, size: size, tenant: index, request: request})
		}
		phase := func(duration time.Duration, measure bool) []soakSample {
			startAt := time.Now()
			tick := time.NewTicker(config.interval)
			sample := time.NewTicker(config.sample)
			defer tick.Stop()
			defer sample.Stop()
			deadline := time.NewTimer(duration)
			defer deadline.Stop()
			sequence := 0
			result := []soakSample{}
			for {
				select {
				case <-t.Context().Done():
					t.Fatal("soak test deadline reached")
					return nil
				case <-deadline.C:
					return result
				case <-tick.C:
					sequence++
					submit(sequence, measure)
				case <-sample.C:
					if !measure {
						continue
					}
					snapshot, err := executionSoakSnapshot(t, db, tenants, startAt)
					if err != nil {
						t.Fatal("soak snapshot failed")
					}
					combined := soakSample{at: time.Since(startAt)}
					for _, item := range snapshot {
						combined.queued += item.queued
						combined.running += item.running
						combined.succeeded += item.succeeded
						combined.failed += item.failed
						combined.oldest = max(combined.oldest, item.oldest)
					}
					result = append(result, combined)
					t.Logf("soak round=%d elapsed_s=%.1f offered=%v limited=%v queued=%d running=%d completed=%d failed=%d oldest_ms=%d tenant_queued=[%d %d] tenant_completed=[%d %d]", round, combined.at.Seconds(), offered, limited, combined.queued, combined.running, combined.succeeded, combined.failed, combined.oldest.Milliseconds(), snapshot[0].queued, snapshot[1].queued, snapshot[0].succeeded, snapshot[1].succeeded)
					if combined.failed != 0 || combined.oldest > config.maxAge {
						t.Fatalf("soak lost stability: failed=%d oldest=%v budget=%v", combined.failed, combined.oldest, config.maxAge)
					}
				}
			}
		}
		verifyJobs := func(jobs []soakJob) ([2][]int64, [2][]int64) {
			var queueMS, finishMS [2][]int64
			for _, job := range jobs {
				result := waitForJobHTTP(t, clients[job.tenant], path+"/"+job.id)
				if result.Status != "succeeded" || result.Attempt != 1 || result.ID != job.id || len(result.Output) != 1 || string(result.Output[definitions[job.tenant].Function.Output[0].ID]) != strconv.Quote(strconv.Itoa(job.size)) {
					t.Fatal("soak task result mismatch or repeated attempt")
				}
				created, e1 := time.Parse(time.RFC3339Nano, result.CreatedAt)
				claimed, e2 := time.Parse(time.RFC3339Nano, result.FirstClaimedAt)
				finished, e3 := time.Parse(time.RFC3339Nano, result.FinishedAt)
				if e1 != nil || e2 != nil || e3 != nil || claimed.Before(created) || finished.Before(claimed) {
					t.Fatal("invalid soak timeline")
				}
				if finished.Sub(created) > config.maxAge {
					t.Fatal("soak task exceeded its age budget between samples")
				}
				queueMS[job.tenant] = append(queueMS[job.tenant], claimed.Sub(created).Milliseconds())
				finishMS[job.tenant] = append(finishMS[job.tenant], finished.Sub(created).Milliseconds())
			}
			return queueMS, finishMS
		}
		_ = phase(config.warmup, false)
		warmupJobs := len(jobs)
		_, _ = verifyJobs(jobs)
		t.Logf("soak round=%d warmup_s=%.1f warmup_completed=%d measured_s=%.1f interval_ms=%d sample_s=%.1f", round, config.warmup.Seconds(), warmupJobs, config.duration.Seconds(), config.interval.Milliseconds(), config.sample.Seconds())
		measuredStarted := time.Now()
		samples := phase(config.duration, true)
		offeringEnded := time.Now()
		measuredJobs := jobs[warmupJobs:]
		queueMS, finishMS := verifyJobs(measuredJobs)
		drain := time.Since(offeringEnded)
		if len(samples) < 3 || len(measuredJobs) < 5 || limited[0]+limited[1] > 0 {
			t.Fatal("soak not a stable admitted load or insufficient samples")
		}
		expectedOffers := float64(config.duration) / float64(config.interval)
		if float64(offered[0]+offered[1]) < expectedOffers*0.95 {
			t.Fatal("soak HTTP latency prevented the configured arrival rate; choose and report a lower target explicitly")
		}
		third := max(1, len(samples)/3)
		var head, tail float64
		for i := 0; i < third; i++ {
			head += float64(samples[i].queued)
			tail += float64(samples[len(samples)-third+i].queued)
		}
		head /= float64(third)
		tail /= float64(third)
		if tail > head+1 {
			t.Fatalf("soak queue grew: first_mean=%.2f last_mean=%.2f", head, tail)
		}
		for index := range clients {
			if len(queueMS[index]) == 0 {
				t.Fatal("soak tenant received no measured work")
			}
			t.Logf("soak_result round=%d tenant=%d offered=%d accepted=%d limited=%d post_P95_ms=%d post_P99_ms=%d queue_P95_ms=%d queue_P99_ms=%d e2e_P95_ms=%d e2e_P99_ms=%d", round, index, offered[index], len(queueMS[index]), limited[index], soakPercentile(postMS[index], 95), soakPercentile(postMS[index], 99), soakPercentile(queueMS[index], 95), soakPercentile(queueMS[index], 99), soakPercentile(finishMS[index], 95), soakPercentile(finishMS[index], 99))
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
		stopA()
		stopB()
		_, claims := workerQueueSamples(t, &logs, len(jobs))
		snapshot, err := executionSoakSnapshot(t, db, tenants, measuredStarted)
		if err != nil {
			t.Fatal("soak final snapshot failed")
		}
		if snapshot[0].queued+snapshot[1].queued+snapshot[0].running+snapshot[1].running != 0 || snapshot[0].failed+snapshot[1].failed != 0 {
			t.Fatal("soak did not drain cleanly")
		}
		var maxQueued, maxRunning int
		var maxOldest time.Duration
		for _, sample := range samples {
			maxQueued = max(maxQueued, sample.queued)
			maxRunning = max(maxRunning, sample.running)
			maxOldest = max(maxOldest, sample.oldest)
		}
		t.Logf("soak_round_complete round=%d offered_s=%.2f actual_offers_per_s=%.3f measured_completed=%d warmup_completed=%d worker_claims=%v drain_s=%.2f first_queue_mean=%.2f last_queue_mean=%.2f max_queued=%d max_running=%d max_oldest_ms=%d", round, offeringEnded.Sub(measuredStarted).Seconds(), float64(offered[0]+offered[1])/offeringEnded.Sub(measuredStarted).Seconds(), len(measuredJobs), warmupJobs, claims, drain.Seconds(), head, tail, maxQueued, maxRunning, maxOldest.Milliseconds())
	}
}
