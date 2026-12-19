package integration_test

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

func verifyOntologyExport(t *testing.T, ctx context.Context, accounts *identity.Store, admin *publicSecurityHTTP,
	meta *httptest.Server, tenant, password string, publishDefinition func(c.Definition) c.CurrentDefinition, python string) {
	t.Helper()
	const namespace = "https://example.test/fixture/"
	// This metadata-only reader has no Data endpoint. Keep its definitions
	// separate from property-bearing Links that require a live grant check.
	var category, group c.Organization
	admin.request("POST", meta.URL+"/metadata/categories", map[string]string{"name": "术语导出分类"}, nil, 201, &category)
	admin.request("POST", meta.URL+"/metadata/groups", map[string]string{"name": "术语组", "categoryId": category.ID}, nil, 201, &group)
	publish := func(d c.Definition) c.CurrentDefinition {
		d.CategoryID, d.GroupID = category.ID, group.ID
		return publishDefinition(d)
	}
	makeSchema := func(name string) c.CurrentDefinition {
		return publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{{Name: "外部标签", DataType: "string", Required: true}},
		}})
	}
	visible, hidden := makeSchema("外部术语"), makeSchema("不可导出术语")
	link := publish(c.Definition{Kind: c.KindLink, Name: "引用不可导出术语", Link: &c.Link{
		SourceSchemaID: visible.Definition.ID, TargetSchemaID: hidden.Definition.ID,
		ForwardName: "引用外部术语", ReverseName: "被外部术语引用", Cardinality: "N:M", OnDelete: "restrict",
	}})
	var role c.Role
	admin.request("POST", meta.URL+"/metadata/admin/roles", c.RoleInput{Name: "术语导出"}, nil, 201, &role)
	admin.request("POST", meta.URL+"/metadata/admin/users", c.UserInput{Username: "rdf-reader", DisplayName: "术语读取者",
		Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	policyPath := meta.URL + "/metadata/admin/policy"
	savePolicy := func(restrict bool) {
		var policy c.PolicyRecord
		admin.request("GET", policyPath, nil, nil, 200, &policy)
		policy.Current.Rules = slices.DeleteFunc(policy.Current.Rules, func(rule c.PermissionRule) bool { return rule.RoleID == role.ID })
		if restrict {
			policy.Current.Rules = append(policy.Current.Rules,
				c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", ResourceID: "*", Operation: "definition.read"},
				c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "deny", ResourceID: hidden.Definition.ID, Operation: "definition.read"})
		}
		header := admin.request("PUT", policyPath, policy.Current, map[string]string{"If-Match": `"` + policy.ETag + `"`}, 200, nil)
		admin.request("POST", policyPath+"/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)
	}
	savePolicy(true)
	gateway := startPythonCLIGateway(t, accounts, meta, nil)
	folder := t.TempDir()
	certificate := savePythonCLICertificate(t, folder, gateway)
	destination := filepath.Join(folder, "definitions.nt")
	run := func(path string) (string, error) {
		return runPythonCLI(ctx, python, "tools.ontology_export", certificate, password,
			"--url", gateway.URL, "--tenant", tenant, "--username", "rdf-reader",
			"--category", category.ID, "--iri-base", namespace, "--output", path)
	}
	if output, err := run(destination); err != nil {
		t.Fatalf("RDF export command failed: %s", output)
	}
	result, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	graph := string(result)
	if !strings.Contains(graph, namespace+"schema/"+visible.Definition.ID) || !strings.Contains(graph, "外部标签") {
		t.Fatal("RDF export did not include the authorized current definition")
	}
	if strings.Contains(graph, hidden.Definition.ID) || strings.Contains(graph, link.Definition.ID) {
		t.Fatal("RDF export disclosed a forbidden endpoint or its relation")
	}
	savePolicy(false)
	blocked := filepath.Join(folder, "forbidden.nt")
	if output, err := run(blocked); err == nil || !strings.Contains(output, "HTTP 403") {
		t.Fatalf("RDF export did not reject policy revocation: %s", output)
	}
	if _, err := os.Stat(blocked); !os.IsNotExist(err) {
		t.Fatal("revoked RDF export left a file")
	}
}
