package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyExecutionProcesses(t *testing.T, binary string, browser, secondSession *executionHTTP, metaServer, dataServer *httptest.Server, fn c.Definition) {
	metadata := httptest.NewServer(metaServer.Config.Handler)
	defer metadata.Close()
	data := httptest.NewServer(dataServer.Config.Handler)
	defer data.Close()
	start := func(t *testing.T, mode, addr string, stderr io.Writer) func() {
		t.Helper()
		processCtx, stop := context.WithCancel(t.Context())
		cmd := exec.CommandContext(processCtx, binary, "-mode="+mode)
		cmd.Stderr = stderr
		cmd.Env = append(os.Environ(), "ONTOLOGY_LISTEN="+addr, "ONTOLOGY_MYSQL_DSN="+os.Getenv("ONTOLOGY_TEST_EXECUTION_DSN"),
			"ONTOLOGY_METADATA_URL="+metadata.URL, "ONTOLOGY_DATA_URL="+data.URL, "ONTOLOGY_SERVICE_TOKEN="+serviceToken,
			"ONTOLOGY_TRUSTED_PROXY_CIDRS=127.0.0.1/32", "ONTOLOGY_EXECUTION_ISOLATION=trusted", "ONTOLOGY_EXECUTION_MAX_CONCURRENT=1")
		if err := cmd.Start(); err != nil {
			stop()
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		shutdown := func() { stop(); <-done }
		t.Cleanup(shutdown)
		return shutdown
	}
	// Allocate a loopback port for the API. The worker must start even while
	// this address is occupied, since worker mode has no HTTP listener.
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	target := &url.URL{Scheme: "http", Host: addr}
	startAPI := func() func() {
		t.Helper()
		stop := start(t, "api", addr, nil)
		client := &http.Client{Timeout: time.Second}
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
			resp, err := client.Get(target.String() + "/healthz")
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					return stop
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("Execution API process did not start")
		return stop
	}
	stopAPI := startAPI()
	gateway := httptest.NewTLSServer(&httputil.ReverseProxy{Rewrite: func(req *httputil.ProxyRequest) {
		req.SetURL(target)
		req.Out.Host = req.In.Host
		req.Out.Header.Set("X-Forwarded-Proto", "https")
	}})
	defer gateway.Close()
	client := *browser
	client.t, client.client = t, gateway.Client()
	path := gateway.URL + "/execution/invocations"
	headers := map[string]string{"Idempotency-Key": c.NewID()}
	intent := c.InvocationRequest{DefinitionID: fn.ID, Input: map[string]json.RawMessage{fn.Function.Input[0].ID: raw("进程")}, Async: true}
	var job c.Invocation
	client.request("POST", path, intent, headers, 202, &job)
	another := *secondSession
	another.t, another.client = t, gateway.Client()
	var revoked c.Invocation
	another.request("POST", path, intent, map[string]string{"Idempotency-Key": c.NewID()}, 202, &revoked)
	secondSession.request("POST", metaServer.URL+"/metadata/auth/logout", nil, nil, 204, nil)
	stopAPI()
	startAPI()
	var queued c.Invocation
	client.request("GET", path+"/"+job.ID, nil, nil, 202, &queued)
	if queued.ID != job.ID || queued.Status != "queued" || queued.Attempt != 0 {
		t.Fatal("API restart lost or claimed the queued job before worker startup")
	}
	stopWorker := start(t, "worker", addr, nil)
	done := waitForJobHTTP(t, &client, path+"/"+job.ID)
	if done.Status != "succeeded" || done.Attempt != 1 || string(done.Output[fn.Function.Output[0].ID]) != `"2"` {
		t.Fatalf("independent worker did not deliver the expected result, status %s attempt %d", done.Status, done.Attempt)
	}
	var replay c.Invocation
	client.request("POST", path, intent, headers, 200, &replay)
	if replay.ID != job.ID || replay.Attempt != 1 {
		t.Fatal("replay through the restarted API created another job")
	}
	rejected := waitForJobHTTP(t, &client, path+"/"+revoked.ID)
	if rejected.Status != "failed" || rejected.Error == nil || rejected.Error.Code != "authorization_or_definition_changed" || len(rejected.Output) != 0 {
		t.Fatal("worker failed to reject a queued job after its original session was revoked")
	}
	stopWorker()
	t.Run("MultiWorkerQueue", func(t *testing.T) {
		if os.Getenv("ONTOLOGY_TEST_WORKER_CAPACITY") != "1" {
			t.Skip("set ONTOLOGY_TEST_WORKER_CAPACITY=1 for the independent worker queue baseline")
		}
		activeClient := client
		activeClient.t = t
		verifyMultiWorkerQueue(t, &activeClient, path, fn, func(log io.Writer) func() { return start(t, "worker", addr, log) })
	})
}

// Fill the tenant queue before starting workers so every run measures the same
// burst. Each process has one slot and shares only the durable service state.
func verifyMultiWorkerQueue(t *testing.T, client *executionHTTP, path string, fn c.Definition, start func(io.Writer) func()) {
	const limit = 32
	type submission struct {
		id, key string
		input   c.InvocationRequest
	}
	jobs := make([]submission, limit+1)
	ids := map[string]bool{}
	for i := range jobs {
		job := &jobs[i]
		job.key = c.NewID()
		job.input = c.InvocationRequest{DefinitionID: fn.ID, Async: true, Input: map[string]json.RawMessage{fn.Function.Input[0].ID: raw(strings.Repeat("甲", i+1))}}
		headers := map[string]string{"Idempotency-Key": job.key}
		if i == limit {
			var failure c.Error
			client.request("POST", path, job.input, headers, 429, &failure)
			if failure.Code != "job_queue_full" {
				t.Fatalf("unexpected admission limit: %s", failure.Code)
			}
			break
		}
		var queued c.Invocation
		client.request("POST", path, job.input, headers, 202, &queued)
		if queued.Status != "queued" || queued.ID == "" || ids[queued.ID] {
			t.Fatal("invalid or duplicate admission")
		}
		job.id, ids[queued.ID] = queued.ID, true
	}
	first := jobs[0]
	var replay c.Invocation
	client.request("POST", path, first.input, map[string]string{"Idempotency-Key": first.key}, 202, &replay)
	if replay.ID != first.id || replay.Attempt != 0 {
		t.Fatal("replay on a full queue did not return the queued job")
	}
	var logs [2]bytes.Buffer
	started := time.Now()
	stopFirst, stopSecond := start(&logs[0]), start(&logs[1])
	var lastFinish time.Time
	for i, job := range jobs[:limit] {
		done := waitForJobHTTP(t, client, path+"/"+job.id)
		if done.ID != job.id || done.Status != "succeeded" || done.Attempt != 1 || string(done.Output[fn.Function.Output[0].ID]) != strconv.Quote(strconv.Itoa(i+1)) {
			t.Fatalf("incorrect result or repeated attempt for job %d", i+1)
		}
		finished, err := time.Parse(time.RFC3339Nano, done.FinishedAt)
		if err != nil {
			t.Fatal("missing completion time")
		}
		if finished.After(lastFinish) {
			lastFinish = finished
		}
	}
	stopFirst()
	stopSecond()
	// Child output is complete after Wait. Count only structured claim lines.
	var queueMS []int
	var claims [2]int
	for i := range logs {
		for _, line := range strings.Split(logs[i].String(), "\n") {
			_, suffix, found := strings.Cut(line, "execution job claimed attempt=1 queue_age_ms=")
			if found {
				ms, err := strconv.Atoi(strings.TrimSpace(suffix))
				if err != nil || ms < 0 {
					t.Fatal("invalid worker queue age")
				}
				queueMS = append(queueMS, ms)
				claims[i]++
			}
		}
	}
	if len(queueMS) != limit || claims[0] == 0 || claims[1] == 0 || !lastFinish.After(started) {
		t.Fatalf("expected both processes to share the burst: %v", claims)
	}
	slices.Sort(queueMS)
	drain := lastFinish.Sub(started)
	t.Logf("jobs=%d limited=1 worker_claims=%v queue_P95_ms=%d queue_P99_ms=%d drain_s=%.2f jobs_per_s=%.2f",
		limit, claims, queueMS[(95*limit+99)/100-1], queueMS[(99*limit+99)/100-1], drain.Seconds(), limit/drain.Seconds())
	retry := jobs[limit]
	headers := map[string]string{"Idempotency-Key": retry.key}
	var queued c.Invocation
	client.request("POST", path, retry.input, headers, 202, &queued)
	if queued.Status != "queued" || ids[queued.ID] || queued.ID == "" {
		t.Fatal("previously limited submission did not enter the drained queue")
	}
	var canceled c.Invocation
	client.request("DELETE", path+"/"+queued.ID, nil, nil, 200, &canceled)
	if canceled.Status != "canceled" || canceled.Attempt != 0 {
		t.Fatal("unexpected attempt on canceled retry")
	}
}
