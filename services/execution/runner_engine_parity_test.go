package execution

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestDockerLocalEngineCreateParity(t *testing.T) {
	if os.Getenv("EXECUTION_TEST_DOCKER") != "1" ||
		os.Getenv("ONTOLOGY_EXECUTION_LOCAL_DOCKER_HOST") == "" ||
		os.Getenv("ONTOLOGY_EXECUTION_LOCAL_DOCKER_CREATE") != "1" {
		t.Skip("requires explicit local Docker Engine create test environment")
	}
	d, _ := dockerTestRunner(t)
	if d.engine == nil || !d.engine.allowCreate {
		t.Fatal("Engine creation was not enabled")
	}

	// Exclude container identity, generated hostnames, timestamps and daemon paths.
	fields := []string{
		"State.Status", "Image", "Config.Image", "Config.Labels",
		"Config.Cmd", "Config.Entrypoint", "Config.WorkingDir", "Config.Env", "Config.User",
		"Config.OpenStdin", "Config.StdinOnce", "Config.Tty",
		"Config.AttachStdin", "Config.AttachStdout", "Config.AttachStderr",
		"HostConfig.AutoRemove", "HostConfig.Runtime", "HostConfig.LogConfig",
		"HostConfig.NetworkMode", "HostConfig.PidMode", "HostConfig.IpcMode",
		"HostConfig.ReadonlyRootfs", "HostConfig.Privileged", "HostConfig.SecurityOpt",
		"HostConfig.CapAdd", "HostConfig.CapDrop", "HostConfig.Devices",
		"HostConfig.Binds", "HostConfig.VolumesFrom", "HostConfig.Tmpfs",
		"HostConfig.PidsLimit", "HostConfig.Memory", "HostConfig.MemorySwap", "HostConfig.NanoCpus",
	}
	parts := make([]string, len(fields))
	for i, field := range fields {
		parts[i] = fmt.Sprintf(`%q:{{json .%s}}`, field, field)
	}
	format := "{" + strings.Join(parts, ",") + "}"

	for _, language := range supportedRuntimes {
		t.Run(language, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			imageID, err := d.inspectRuntimeImage(ctx, d.imageFor(language))
			if err != nil {
				t.Fatal("runtime image inspection failed")
			}
			newName := func(source string) string {
				name := "ontology-" + language + "-" + c.NewID()
				// Register before creation in case the response is lost.
				t.Cleanup(func() {
					cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
					defer stop()
					if d.cleanupName(cleanup, name) != nil {
						t.Errorf("%s container cleanup failed", source)
					}
				})
				return name
			}
			deadline := time.Now().Add(2 * time.Minute).Unix()
			engineName := newName("Engine")
			if err := d.createRuntimeContainer(ctx, language, imageID, engineName, deadline); err != nil {
				t.Fatal("Engine container creation failed")
			}
			cliName := newName("CLI")
			if err := d.exec(ctx, runtimeContainerArgs(language, imageID, cliName, deadline)...).Run(); err != nil {
				t.Fatal("CLI container creation failed")
			}

			inspect := func(source, name string) map[string]any {
				t.Helper()
				out, err := d.exec(ctx, "container", "inspect", "--format", format, name).Output()
				var values map[string]any
				if err != nil || json.Unmarshal(out, &values) != nil || len(values) != len(fields) {
					t.Fatalf("%s container inspection failed", source)
				}
				if values["State.Status"] != "created" {
					t.Fatalf("%s container did not remain in created state", source)
				}
				return values
			}
			got, want := inspect("Engine", engineName), inspect("CLI", cliName)
			for _, field := range fields {
				if !reflect.DeepEqual(got[field], want[field]) {
					t.Errorf("Engine and CLI differ on %s", field)
				}
			}
		})
	}
}
