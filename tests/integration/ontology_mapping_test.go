package integration_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

// Separate TLS origins and categories share the isolated test backend.
func verifyMappedFacts(t *testing.T, ctx context.Context, accounts *identity.Store, admin *publicSecurityHTTP,
	meta, data *httptest.Server, tenant, password string, publish func(c.Definition) c.CurrentDefinition,
	python string, reader c.User, origin, certificate string) {
	const base = "https://example.test/mapped/"
	var category, group c.Organization
	var session c.Session
	admin.request("GET", meta.URL+"/metadata/auth/session", nil, nil, 200, &session)
	admin.request("POST", meta.URL+"/metadata/categories", map[string]string{"name": "实例映射源"}, nil, 201, &category)
	admin.request("POST", meta.URL+"/metadata/groups", map[string]string{"name": "来源", "categoryId": category.ID}, nil, 201, &group)
	create := func(d c.Definition) string {
		d.CategoryID, d.GroupID = category.ID, group.ID
		return publish(d).Definition.ID
	}
	// The same source field ID in unrelated schemas must stay owner-scoped.
	field := c.NewID()
	model := func(name string) string {
		return create(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{{ID: field, Name: "编号", DataType: "int64", Required: true}}}})
	}
	a, b := model("映射来源"), model("映射目标")
	link := create(c.Definition{Kind: c.KindLink, Name: "映射指向", Link: &c.Link{SourceSchemaID: a, TargetSchemaID: b,
		ForwardName: "指向", ReverseName: "来自", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	instance := func(schema, value string) string {
		var row c.Instance
		admin.request("POST", data.URL+"/data/schemas/"+schema+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(),
			Values: map[string]json.RawMessage{field: raw(value)}}, nil, 201, &row)
		return row.ID
	}
	first, second := instance(a, "9007199254740993"), instance(b, "42")
	admin.request("POST", data.URL+"/data/transactions", c.WriteTransactionRequest{IdempotencyKey: c.NewID(),
		Links: []c.TransactionLinkCreate{{ClientKey: "edge", LinkID: link, Source: c.TransactionEndpoint{ID: first}, Target: c.TransactionEndpoint{ID: second}}}}, nil, 200, nil)
	folder := t.TempDir()
	defs, facts, receipt := filepath.Join(folder, "definitions.nt"), filepath.Join(folder, "facts.nt"), filepath.Join(folder, "import.jsonl")
	selectIDs := []string{"--select", a, field, "--select", b, field, "--link", link}
	export := func(module, path string, extra ...string) {
		args := []string{"--url", origin, "--tenant", tenant, "--username", "admin", "--category", category.ID, "--iri-base", base, "--output", path}
		if output, err := runPythonCLI(ctx, python, module, certificate, password, append(args, extra...)...); err != nil {
			t.Fatalf("source export failed: %s", output)
		}
	}
	export("tools.ontology_export", defs)
	export("tools.ontology_facts", facts, selectIDs...)
	gateway := startPythonCLIGateway(t, accounts, meta, data)
	cert := savePythonCLICertificate(t, folder, gateway)
	run := func(module string, args ...string) string {
		t.Helper()
		output, err := runPythonCLI(ctx, python, module, cert, password, args...)
		if err != nil {
			t.Fatalf("mapped import failed: %s", output)
		}
		return output
	}
	args := []string{defs, "--url", gateway.URL, "--tenant", tenant, "--username", "admin", "--category-name", "实例映射新分类",
		"--group-name", "新定义", "--managed-link", link}
	var plan struct{ SHA256 string }
	var result struct {
		CategoryID string
		IDs        map[string]string
	}
	if json.Unmarshal([]byte(run("tools.ontology_import", args...)), &plan) != nil ||
		json.Unmarshal([]byte(run("tools.ontology_import", append(args, "--apply", plan.SHA256, "--receipt", receipt)...)), &result) != nil {
		t.Fatal("invalid target definition report")
	}
	batch := c.NewID()
	load := func(user c.User) []string {
		return append([]string{facts, "--url", gateway.URL, "--tenant", tenant, "--username", user.Username, "--user-id", user.ID,
			"--category", result.CategoryID, "--iri-base", base, "--batch", batch, "--definitions", defs, "--definition-receipt", receipt}, selectIDs...)
	}
	type report struct {
		Plan                string
		Mapping             map[string]string
		Objects, Links      int
		Committed, Replayed bool
	}
	const module = "tools.ontology_load_facts"
	check := func(args []string) report {
		var out report
		if json.Unmarshal([]byte(run(module, args...)), &out) != nil || len(out.Plan) != 64 || out.Objects != 2 || out.Links != 1 {
			t.Fatal("invalid mapped plan")
		}
		return out
	}
	reject := func(user c.User, digest, reason string) {
		output, err := runPythonCLI(ctx, python, module, cert, password, append(load(user), "--apply", digest)...)
		if err == nil || !strings.Contains(output, reason) {
			t.Fatalf("expected %s, got %s", reason, output)
		}
	}
	reject(reader, check(load(reader)).Plan, "事务未提交")
	reject(session.User, "wrong", "摘要")
	preview := check(load(session.User))
	x, y, edge := result.IDs[base+"schema/"+a], result.IDs[base+"schema/"+b], result.IDs[base+"link/"+link]
	left, right := preview.Mapping[base+"field/"+a+"/"+field], preview.Mapping[base+"field/"+b+"/"+field]
	if x == a || y == b || link == edge || left == right || left == field || right == field || preview.Committed ||
		preview.Mapping[base+"schema/"+a] != x || preview.Mapping[base+"schema/"+b] != y || preview.Mapping[base+"link/"+link] != edge {
		t.Fatal("mapped identities were reused or lost")
	}
	query := func(schema, key string, via *c.LinkTraversal) []c.Instance {
		var rows c.QueryResult
		admin.request("POST", data.URL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: schema}, Via: via,
			Select: []string{key}, Page: c.Page{Limit: 10}}, nil, 200, &rows)
		return rows.Data
	}
	if len(query(x, left, nil))+len(query(y, right, nil)) != 0 {
		t.Fatal("preview or denied mapping mutated target")
	}
	apply := append(load(session.User), "--apply", preview.Plan)
	created, replay := check(apply), check(apply)
	rows := query(x, left, nil)
	if !created.Committed || created.Replayed || !replay.Committed || !replay.Replayed || len(rows) != 1 ||
		rows[0].ID == first || string(rows[0].Values[left]) != `"9007199254740993"` || len(query(y, right, nil)) != 1 {
		t.Fatal("mapped transaction replay or int64 mismatch")
	}
	targets := query(y, right, &c.LinkTraversal{LinkID: edge, Direction: "out", InstanceID: rows[0].ID})
	if len(targets) != 1 || targets[0].ID == second || string(targets[0].Values[right]) != `"42"` {
		t.Fatal("mapped edge endpoint mismatch")
	}
}
