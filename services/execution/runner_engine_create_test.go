package execution

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestLocalEngineCreateRequiresOptIn(t *testing.T) {
	host := "unix:///var/run/docker.sock"
	if runtime.GOOS == "windows" {
		host = "npipe:////./pipe/docker_engine"
	}
	var d DockerRunner
	if d.ConfigureLocalEngine("", "1") == nil || d.ConfigureLocalEngine(host, "yes") == nil ||
		d.ConfigureLocalEngine("tcp://localhost:2375", "1") == nil || d.engine != nil {
		t.Fatal("invalid configuration accepted")
	}
	for _, flag := range []string{"1", "0", ""} {
		if err := d.ConfigureLocalEngine(host, flag); err != nil || d.engine == nil || d.engine.allowCreate != (flag == "1") {
			t.Fatalf("create flag %q: %v", flag, err)
		}
	}
	calls := 0
	d.command = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		calls++
		if len(args) < 4 || args[0] != "--host" || args[1] != host || args[2] != "create" || args[3] != "--runtime=runsc" {
			t.Fatal("read-only mode did not preserve pinned CLI creation")
		}
		return helperCommand(ctx, 0, "")
	}
	if err := d.createRuntimeContainer(t.Context(), "python", engineTestID, engineTestName, 42); err != nil || calls != 1 {
		t.Fatal("read-only mode must use CLI")
	}
}

func TestLocalEngineCreateSandbox(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: engineTestTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Method != http.MethodPost || r.URL.Path != "/v1.44/containers/create" ||
			r.URL.RawQuery != "name="+engineTestName || r.Header.Get("Content-Type") != "application/json" {
			t.Fatal("unexpected create request")
		}
		var cfg struct {
			Image, User string
			Cmd         []string
			Labels      map[string]string
			HostConfig  struct {
				Runtime, NetworkMode                    string
				ReadonlyRootfs, AutoRemove              bool
				Memory, MemorySwap, PidsLimit, NanoCpus int64
				CapDrop, SecurityOpt                    []string
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			t.Fatal(err)
		}
		h := cfg.HostConfig
		if cfg.Image != engineTestID || cfg.User != "65534:65534" || len(cfg.Cmd) != 6 || cfg.Cmd[5] != pythonWrapper ||
			cfg.Labels["ontology.execution.runtime"] != "python" || cfg.Labels["ontology.execution.deadline"] != "42" ||
			h.Runtime != "runsc" || h.NetworkMode != "none" || !h.ReadonlyRootfs || !h.AutoRemove ||
			h.Memory != 128<<20 || h.MemorySwap != h.Memory || h.PidsLimit != 64 || h.NanoCpus != 1_000_000_000 ||
			strings.Join(h.CapDrop, ",") != "ALL" || strings.Join(h.SecurityOpt, ",") != "no-new-privileges" {
			t.Fatal("unexpected sandbox configuration")
		}
		return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{"Id":"` + strings.Repeat("a", 64) + `","Warnings":null}`))}, nil
	})}
	d := DockerRunner{engine: &localDockerEngine{client: client, allowCreate: true}}
	for _, mode := range []string{"", "sandbox"} {
		d.Isolation = mode
		if err := d.createRuntimeContainer(t.Context(), "python", engineTestID, engineTestName, 42); err != nil {
			t.Fatal(err)
		}
	}
	if d.createRuntimeContainer(t.Context(), "go", engineTestID, engineTestName, 42) == nil ||
		d.createRuntimeContainer(t.Context(), "python", "python:latest", engineTestName, 42) == nil ||
		d.createRuntimeContainer(t.Context(), "python", engineTestID, engineTestName+"&extra=1", 42) == nil || requests != 2 {
		t.Fatal("invalid creation reached the local engine")
	}
}

func TestLocalEngineCreateUnconfirmed(t *testing.T) {
	valid := `{"Id":"` + strings.Repeat("a", 64) + `"}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"conflict", 409, valid},
		{"unexpected status", 200, valid},
		{"invalid id", 201, `{"Id":"bad"}`},
		{"warning", 201, valid[:len(valid)-1] + `,"Warnings":["private-daemon-detail"]}`},
		{"truncated", 201, valid[:len(valid)-1]},
		{"lost response", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var name string
			var creates, removes int
			client := &http.Client{Transport: engineTestTransport(func(r *http.Request) (*http.Response, error) {
				creates++
				name = r.URL.Query().Get("name")
				body, err := io.ReadAll(r.Body)
				if err != nil || runtimeContainerName(name) != "python" || strings.Contains(string(body), engineTestPrivate) {
					t.Fatal("invalid name or user payload in create")
				}
				if tc.status == 0 {
					return nil, errors.New(engineTestPrivate)
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			d := DockerRunner{Isolation: "trusted", engine: &localDockerEngine{client: client, host: "local", allowCreate: true},
				command: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
					if len(args) != 5 || args[0] != "--host" || args[1] != "local" || args[2] != "rm" || args[3] != "--force" || args[4] != name {
						t.Fatal("unexpected fallback, start or cleanup")
					}
					removes++
					return helperCommand(ctx, 0, "")
				}}
			_, err := d.runContainer(t.Context(), &c.ScriptRuntime{Language: "python", TimeoutSeconds: 5}, []byte(engineTestPrivate), engineTestID, true)
			var failure *RunError
			if !errors.As(err, &failure) || failure.Code != "runtime_unavailable" || strings.Contains(err.Error(), engineTestPrivate) || creates != 1 || removes != 1 {
				t.Fatal("unconfirmed creation must fail safely after cleanup")
			}
		})
	}
}
