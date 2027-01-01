package integration_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

func verifyOntologyMigrate(t *testing.T, ctx context.Context, accounts *identity.Store, admin *publicSecurityHTTP,
	meta *httptest.Server, tenant, password string, publish func(c.Definition) c.CurrentDefinition, python string) {
	group := func(category, name string) string {
		var g c.Organization
		admin.request("POST", meta.URL+"/metadata/groups", map[string]string{"name": name, "categoryId": category}, nil, 201, &g)
		return g.ID
	}
	directory := func(name string) (string, string) {
		var category c.Organization
		admin.request("POST", meta.URL+"/metadata/categories", map[string]string{"name": name}, nil, 201, &category)
		return category.ID, group(category.ID, "原有分组")
	}
	source, sourceGroup := directory("迁移来源")
	target, originalGroup := directory("迁移目标")
	newGroup := group(target, "新增分组")
	create := func(category, group, name string, values ...c.EnumValue) c.CurrentDefinition {
		return publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindEnum, Name: name,
			Enum: &c.Enum{Values: values}})
	}
	ok := c.EnumValue{Code: "ok", Label: "有效"}
	archived := c.EnumValue{Code: "archived", Label: "归档"}
	create(source, sourceGroup, "记录状态", ok, archived)
	create(source, sourceGroup, "校验结果", ok)
	existing := create(target, originalGroup, "记录状态", ok)

	gateway := startPythonCLIGateway(t, accounts, meta, nil)
	folder := t.TempDir()
	certificate := savePythonCLICertificate(t, folder, gateway)
	path := filepath.Join(folder, "source.nt")
	common := []string{"--url", gateway.URL, "--tenant", tenant, "--username", "admin"}
	if output, err := runPythonCLI(ctx, python, "tools.ontology_export", certificate, password,
		append(common, "--category", source, "--iri-base", "https://example.test/migration/", "--output", path)...); err != nil {
		t.Fatalf("export migration source: %s", output)
	}
	run := func(extra ...string) (string, error) {
		args := append(common, path, "--category", target, "--group", newGroup)
		return runPythonCLI(ctx, python, "tools.ontology_migrate", certificate, password, append(args, extra...)...)
	}
	preview := func() string {
		t.Helper()
		output, err := run()
		var result struct{ SHA256 string }
		if err != nil || json.Unmarshal([]byte(output), &result) != nil || len(result.SHA256) != 64 {
			t.Fatalf("migration preview failed: %s", output)
		}
		return result.SHA256
	}
	list := func(view string) map[string]c.CurrentDefinition {
		t.Helper()
		var page struct{ Data []c.CurrentDefinition }
		admin.request("GET", meta.URL+"/metadata/definitions?categoryId="+target+"&view="+view, nil, nil, 200, &page)
		byName := make(map[string]c.CurrentDefinition)
		for _, item := range page.Data {
			byName[item.Definition.Name] = item
		}
		return byName
	}
	stale := preview()
	preserved := create(target, originalGroup, "目标独有", ok)
	receipt := filepath.Join(folder, "migration.jsonl")
	if output, err := run("--apply", stale, "--receipt", receipt); err == nil || !strings.Contains(output, "摘要") {
		t.Fatalf("expected stale migration digest rejection: %s", output)
	}
	before := list("current")
	if len(before) != 2 || before["记录状态"].ETag != existing.ETag || len(list("draft")) != 0 {
		t.Fatal("preview or stale migration changed the destination")
	}
	digest := preview()
	output, err := run("--apply", digest, "--receipt", receipt)
	var result struct{ Completed int }
	if err != nil || json.Unmarshal([]byte(output), &result) != nil || result.Completed != 2 {
		t.Fatalf("expected two completed migration steps: %s", output)
	}
	output, err = runPythonCLI(ctx, python, "tools.ontology_receipt", certificate, "", receipt)
	var progress struct {
		SHA256    string
		Completed int
		Complete  bool
	}
	if err != nil || json.Unmarshal([]byte(output), &progress) != nil || !progress.Complete ||
		progress.Completed != 2 || progress.SHA256 != digest {
		t.Fatal("expected a complete migration receipt matching the approved plan")
	}
	current := list("current")
	added, updated := current["校验结果"].Definition, current["记录状态"].Definition
	if len(current) != 3 || current["目标独有"].ETag != preserved.ETag || len(list("draft")) != 0 ||
		added.ID == "" || added.GroupID != newGroup || added.Enum == nil || !slices.Equal(added.Enum.Values, []c.EnumValue{ok}) ||
		updated.ID != existing.Definition.ID || updated.GroupID != originalGroup || updated.Enum == nil ||
		!slices.Equal(updated.Enum.Values, []c.EnumValue{ok, archived}) {
		t.Fatal("migration failed to preserve target identity, group or enumeration values")
	}
}
