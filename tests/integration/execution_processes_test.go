package integration_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyExecutionProcesses(t *testing.T, binary string, browser, secondSession *executionHTTP, metaServer, dataServer *httptest.Server, fn c.Definition) {
	metadata := httptest.NewServer(metaServer.Config.Handler)
	defer metadata.Close()
	data := httptest.NewServer(dataServer.Config.Handler)
	defer data.Close()
	start := func(mode, addr string) func() {
		t.Helper()
		processCtx, stop := context.WithCancel(t.Context())
		cmd := exec.CommandContext(processCtx, binary, "-mode="+mode)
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
		stop := start("api", addr)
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
	start("worker", addr)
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
}
