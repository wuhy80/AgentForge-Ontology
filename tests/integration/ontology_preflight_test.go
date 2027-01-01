package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

func verifyOntologyPreflight(t *testing.T, ctx context.Context, accounts *identity.Store, admin *publicSecurityHTTP,
	meta *httptest.Server, tenant, password string, publish func(c.Definition) c.CurrentDefinition, python string) {
	createDirectory := func(name string) (string, string) {
		var category, group c.Organization
		admin.request("POST", meta.URL+"/metadata/categories", map[string]string{"name": name}, nil, 201, &category)
		admin.request("POST", meta.URL+"/metadata/groups", map[string]string{"name": "预检定义", "categoryId": category.ID}, nil, 201, &group)
		return category.ID, group.ID
	}
	source, sourceGroup := createDirectory("预检来源")
	target, targetGroup := createDirectory("预检目标")
	createEnum := func(category, group, name string) {
		publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindEnum, Name: name,
			Enum: &c.Enum{Values: []c.EnumValue{{Code: "ok", Label: "有效"}}}})
	}
	createEnum(source, sourceGroup, "来源状态")
	// Guard only the CLI traffic. Fixture setup uses the original admin endpoint.
	guard := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" && !(r.Method == "POST" && (r.URL.Path == "/metadata/auth/login" || r.URL.Path == "/metadata/auth/logout")) {
			t.Errorf("unexpected write during preflight: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		meta.Config.Handler.ServeHTTP(w, r)
	})
	gateway := startPythonCLIGateway(t, accounts, &httptest.Server{Config: &http.Server{Handler: guard}}, nil)
	folder := t.TempDir()
	certificate := savePythonCLICertificate(t, folder, gateway)
	path := filepath.Join(folder, "source.nt")
	common := []string{"--url", gateway.URL, "--tenant", tenant, "--username", "admin"}
	if output, err := runPythonCLI(ctx, python, "tools.ontology_export", certificate, password,
		append(common, "--category", source, "--iri-base", "https://example.test/preflight/", "--output", path)...); err != nil {
		t.Fatalf("export preflight source: %s", output)
	}
	run := func(extra ...string) (string, error) {
		args := append(common, path, "--category", target)
		return runPythonCLI(ctx, python, "tools.ontology_preflight", certificate, password, append(args, extra...)...)
	}
	preview := func(extra ...string) string {
		t.Helper()
		output, err := run(extra...)
		var result struct {
			SHA256    string
			Confirmed *bool
			Plan      struct {
				Blocked *bool
				Steps   []struct{ Name, Action string }
			}
		}
		if err != nil || json.Unmarshal([]byte(output), &result) != nil || len(result.SHA256) != 64 ||
			result.Confirmed == nil || *result.Confirmed != (len(extra) > 0) ||
			result.Plan.Blocked == nil || *result.Plan.Blocked || len(result.Plan.Steps) != 1 ||
			result.Plan.Steps[0].Name != "来源状态" || result.Plan.Steps[0].Action != "create" {
			t.Fatalf("unexpected preflight result: %s", output)
		}
		return result.SHA256
	}
	digest := preview()
	if preview("--confirm", digest) != digest {
		t.Fatal("confirmation changed the plan digest")
	}
	createEnum(target, targetGroup, "目标独有状态")
	if preview() == digest {
		t.Fatal("target change did not invalidate the preview")
	}
	if output, err := run("--confirm", digest); err == nil || !strings.Contains(output, "摘要") {
		t.Fatalf("stale digest was not rejected: %s", output)
	}
}
