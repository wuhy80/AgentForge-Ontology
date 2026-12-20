package execution

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestLocalEngineConfiguration(t *testing.T) {
	d := &DockerRunner{}
	if d.UseLocalEngine("") != nil || d.engine != nil {
		t.Fatal("CLI mode must be the default")
	}
	for _, bad := range []string{"tcp://localhost:2375", "http://localhost", "ssh://local", "unix://relative", "unix:///tmp/../socket", "npipe:////remote/pipe/docker_engine", "npipe:////./pipe/unknown"} {
		if d.UseLocalEngine(bad) == nil || d.engine != nil {
			t.Fatalf("unsupported endpoint accepted: %q", bad)
		}
	}
	host := "unix:///var/run/docker.sock"
	if runtime.GOOS == "windows" {
		host = "npipe:////./pipe/dockerDesktopLinuxEngine"
	}
	if err := d.UseLocalEngine(host); err != nil {
		t.Fatal(err)
	}
	client := d.engine.client
	if client.Transport.(*http.Transport).Proxy != nil || client.CheckRedirect == nil || !errors.Is(client.CheckRedirect(nil, nil), http.ErrUseLastResponse) {
		t.Fatal("local engine requests must not be redirected or proxied")
	}
	if got := d.exec(t.Context(), "ps").Args[1:]; !slices.Equal(got, []string{"--host", host, "ps"}) {
		t.Fatal("Docker CLI not bound to the same engine")
	}
}

func TestLocalEngineCleanupProof(t *testing.T) {
	for _, tc := range []struct {
		name, body        string
		attached, failCLI bool
		removes           int
	}{
		{"auto removed", "[]", true, false, 0},
		{"still present", "[{}]", true, false, 1},
		{"ambiguous", "null", true, false, 1},
		{"failed start", "", false, false, 1},
		{"cleanup unconfirmed", "null", true, true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &localDockerEngine{host: "test"}
			if tc.attached {
				engine = engineAbsentQuery.response(t, 200, tc.body)
				engine.host = "test"
			}
			removes := 0
			d := &DockerRunner{engine: engine, command: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				if len(args) < 4 || args[0] != "--host" || args[1] != "test" || !strings.Contains(strings.Join(args, " "), engineTestName) {
					t.Fatal("cleanup used wrong daemon or container")
				}
				switch args[2] {
				case "rm":
					removes++
				case "ps":
				default:
					t.Fatal("unexpected command")
				}
				if tc.failCLI {
					return helperCommand(ctx, 1, "")
				}
				return helperCommand(ctx, 0, "")
			}}
			err := d.cleanup(t.Context(), engineTestName, tc.attached)
			if (err != nil) != tc.failCLI || d.cleanupPending() != tc.failCLI || removes != tc.removes {
				t.Fatalf("cleanup err=%v pending=%t removes=%d", err, d.cleanupPending(), removes)
			}
		})
	}
}

func TestDockerLocalEngineContainerLifecycle(t *testing.T) {
	if os.Getenv("EXECUTION_TEST_DOCKER") != "1" || os.Getenv("ONTOLOGY_EXECUTION_LOCAL_DOCKER_HOST") == "" {
		t.Skip("requires explicit local Docker Engine test environment")
	}
	d, id := dockerTestRunner(t)
	name := "ontology-python-" + c.NewID()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	deadline := time.Now().Add(2 * time.Minute).Unix()
	if err := d.exec(ctx, runtimeContainerArgs("python", id, name, deadline)...).Run(); err != nil {
		t.Fatal("isolated container creation failed")
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := d.cleanupName(cleanup, name); err != nil {
			t.Error(err)
		}
	})
	check := func(want bool) {
		t.Helper()
		absent, err := d.engine.absent(ctx, name)
		if err != nil || absent != want {
			t.Fatalf("absence=%t, want %t, err=%v", absent, want, err)
		}
	}
	check(false)
	rows, err := d.engine.runtimeContainers(ctx)
	if err != nil || rows[name] != deadline {
		t.Fatalf("did not find the created container with deadline %s: %v", strconv.FormatInt(deadline, 10), err)
	}
	if err := d.recoverContainers(ctx); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := d.cleanup(ctx, name, true); err != nil {
		t.Fatal(err)
	}
	check(true)
}
