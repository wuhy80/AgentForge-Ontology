package integration_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

func verifyOntologyImport(t *testing.T, ctx context.Context, accounts *identity.Store, admin *publicSecurityHTTP,
	meta *httptest.Server, tenant, password string, publish func(c.Definition) c.CurrentDefinition, python string) {
	t.Helper()
	const base = "https://example.test/import/"
	var category, group c.Organization
	admin.request("POST", meta.URL+"/metadata/categories", map[string]string{"name": "语义交换源"}, nil, 201, &category)
	admin.request("POST", meta.URL+"/metadata/groups", map[string]string{"name": "原始定义", "categoryId": category.ID}, nil, 201, &group)
	create := func(d c.Definition) string {
		d.CategoryID, d.GroupID = category.ID, group.ID
		return publish(d).Definition.ID
	}
	enum := create(c.Definition{Kind: c.KindEnum, Name: "状态类别", Enum: &c.Enum{Values: []c.EnumValue{{Code: "ok", Label: "有效"}}}})
	baseID := create(c.Definition{Kind: c.KindSchema, Name: "抽象单据", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
		Abstract: true, Properties: []c.Property{}}})
	parent := create(c.Definition{Kind: c.KindSchema, Name: "原始单据", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
		BaseSchemaRef: &c.SchemaReference{ID: baseID},
		Properties:    []c.Property{{Name: "状态", DataType: "string", EnumID: enum, Nullable: true}}}})
	child := create(c.Definition{Kind: c.KindSchema, Name: "明细单据", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
		BaseSchemaRef: &c.SchemaReference{ID: parent}, Properties: []c.Property{{Name: "数量", DataType: "int64", Nullable: true}}}})
	link := create(c.Definition{Kind: c.KindLink, Name: "归档", Link: &c.Link{SourceSchemaID: child, TargetSchemaID: parent,
		ForwardName: "归档到", ReverseName: "包含明细", Cardinality: "N:M", OnDelete: "restrict"}})
	gateway := startPythonCLIGateway(t, accounts, meta, nil)
	folder := t.TempDir()
	certificate := savePythonCLICertificate(t, folder, gateway)
	path := filepath.Join(folder, "source.nt")
	common := []string{"--url", gateway.URL, "--tenant", tenant, "--username", "admin"}
	if output, err := runPythonCLI(ctx, python, "tools.ontology_export", certificate, password,
		append(common, "--category", category.ID, "--iri-base", base, "--output", path)...); err != nil {
		t.Fatalf("export source graph: %s", output)
	}
	run := func(extra ...string) (string, error) {
		args := append(common, path, "--category-name", "语义交换目标", "--group-name", "导入定义")
		return runPythonCLI(ctx, python, "tools.ontology_import", certificate, password, append(args, extra...)...)
	}
	output, err := run()
	var preview struct{ SHA256 string }
	if err != nil || json.Unmarshal([]byte(output), &preview) != nil || len(preview.SHA256) != 64 {
		t.Fatalf("import preview failed: %s", output)
	}
	receipt := filepath.Join(folder, "receipt.jsonl")
	if output, err := run("--apply", strings.Repeat("0", 64), "--receipt", receipt); err == nil || !strings.Contains(output, "摘要") {
		t.Fatal("wrong import digest did not stop publication")
	}
	output, err = run("--apply", preview.SHA256, "--receipt", receipt)
	var result struct {
		CategoryID, GroupID string
		IDs                 map[string]string
	}
	if err != nil || json.Unmarshal([]byte(output), &result) != nil || len(result.IDs) != 5 || result.CategoryID == category.ID {
		t.Fatalf("import command failed: %s", output)
	}
	get := func(kind, old string) c.Definition {
		id := result.IDs[base+kind+"/"+old]
		if id == "" || id == old {
			t.Fatal("source identity reused or missing")
		}
		var current c.CurrentDefinition
		admin.request("GET", meta.URL+"/metadata/definitions/"+id, nil, nil, 200, &current)
		d := current.Definition
		if current.Status != "active" || d.CategoryID != result.CategoryID || d.GroupID != result.GroupID || d.TenantID != tenant {
			t.Fatal("import did not publish in the new destination")
		}
		return d
	}
	e, p, s, l := get("enum", enum), get("schema", parent), get("schema", child), get("link", link)
	root := get("schema", baseID)
	if !root.Schema.Abstract || p.Schema.Abstract || s.Schema.Abstract || p.Schema.BaseSchemaRef.ID != root.ID ||
		len(root.Schema.Properties) != 0 || e.Enum.Values[0].Code != "ok" || p.Schema.Properties[0].EnumID != e.ID || s.Schema.BaseSchemaRef.ID != p.ID ||
		len(s.Schema.Properties) != 2 || s.Schema.Properties[0].InheritedFrom != p.ID ||
		l.Link.SourceSchemaID != s.ID || l.Link.TargetSchemaID != p.ID || l.Link.StorageBinding != nil {
		t.Fatal("imported graph did not resolve new identities")
	}
	if content, err := os.ReadFile(receipt); err != nil || strings.Count(string(content), `"stage": "active"`) != 5 {
		t.Fatal("publication receipt incomplete")
	}
	if output, err := run("--apply", preview.SHA256, "--receipt", receipt+".new"); err == nil || !strings.Contains(output, "HTTP 409") {
		t.Fatalf("import into existing category was not rejected: %s", output)
	}
}
