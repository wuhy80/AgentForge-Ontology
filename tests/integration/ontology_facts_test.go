package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

func verifyOntologyFacts(t *testing.T, ctx context.Context, accounts *identity.Store, admin *publicSecurityHTTP,
	meta, data *httptest.Server, tenant, password, category string, publish func(c.Definition) c.CurrentDefinition, python string) {
	t.Helper()
	const base = "https://example.test/facts/"
	name, amount, scope, secret := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	source := publish(c.Definition{Kind: c.KindSchema, Name: "实例图目录", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
		Properties: []c.Property{{ID: name, Name: "目录名", DataType: "string", Required: true}}}}).Definition.ID
	target := publish(c.Definition{Kind: c.KindSchema, Name: "实例图记录", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
		Properties: []c.Property{{ID: amount, Name: "金额", DataType: "decimal", Precision: 24, Scale: 3, Required: true},
			{ID: scope, Name: "范围", DataType: "string", Required: true}, {ID: secret, Name: "隐藏字段", DataType: "string", Required: true}}}}).Definition.ID
	link := publish(c.Definition{Kind: c.KindLink, Name: "目录记录", Link: &c.Link{SourceSchemaID: source, TargetSchemaID: target,
		ForwardName: "记录", ReverseName: "所属目录", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}}).Definition.ID
	temporal := publish(c.Definition{Kind: c.KindLink, Name: "目录历史记录", Link: &c.Link{SourceSchemaID: source, TargetSchemaID: target,
		ForwardName: "历史记录", ReverseName: "历史目录", Temporal: true, Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}}).Definition.ID
	note, cost := c.NewID(), c.NewID()
	propertyLink := publish(c.Definition{Kind: c.KindLink, Name: "目录属性记录", Link: &c.Link{SourceSchemaID: source, TargetSchemaID: target,
		ForwardName: "附加记录", ReverseName: "附加目录", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
		Properties: []c.LinkProperty{{ID: note, Name: "说明", DataType: "string"}, {ID: cost, Name: "金额", DataType: "decimal"}}}}).Definition.ID
	var root c.Instance
	admin.request("POST", data.URL+"/data/schemas/"+source+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(),
		Values: map[string]json.RawMessage{name: raw("演示目录")}}, nil, 201, &root)
	hidden := ""
	for _, count := range []int{100, 2} {
		var items []c.BulkWriteItem
		for i := range count {
			area := "public"
			if count == 2 && i == 1 {
				area = "private"
			}
			items = append(items, c.BulkWriteItem{ClientKey: "item-" + strconv.Itoa(i), Values: map[string]json.RawMessage{
				amount: raw("9007199254740993.001"), scope: raw(area), secret: raw("不可披露的值")}})
		}
		var result c.BulkWriteResult
		admin.request("POST", data.URL+"/data/schemas/"+target+"/instances/bulk-create", c.BulkWriteRequest{IdempotencyKey: c.NewID(), Items: items}, nil, 200, &result)
		if !result.Committed || len(result.Results) != count {
			t.Fatal("RDF fixture object count")
		}
		var edges []c.TransactionLinkCreate
		for _, row := range result.Results {
			edges = append(edges, c.TransactionLinkCreate{ClientKey: row.ClientKey, LinkID: link, Source: c.TransactionEndpoint{ID: root.ID}, Target: c.TransactionEndpoint{ID: row.ID}})
		}
		hidden = result.Results[count-1].ID
		admin.request("POST", data.URL+"/data/transactions", c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Links: edges}, nil, 200, nil)
		for i := range edges {
			edges[i].LinkID, edges[i].ValidFrom, edges[i].ValidTo = temporal, "2000-01-01T00:00:00.000001Z", "2001-01-01T00:00:00Z"
		}
		var historical c.WriteTransactionResult
		admin.request("POST", data.URL+"/data/transactions", c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Links: edges}, nil, 200, &historical)
		if !historical.Committed || len(historical.LinkResults) != count {
			t.Fatal("historical RDF fixture edge count")
		}
		if count == 2 {
			admin.request("POST", data.URL+"/data/links/"+propertyLink+"/instances", c.LinkWriteRequest{SourceID: root.ID,
				TargetID: result.Results[0].ID, Values: map[string]json.RawMessage{note: raw("可见"), cost: raw("12.001")}}, nil, 201, nil)
		}
	}
	var role c.Role
	admin.request("POST", meta.URL+"/metadata/admin/roles", c.RoleInput{Name: "事实读取"}, nil, 201, &role)
	var reader c.User
	admin.request("POST", meta.URL+"/metadata/admin/users", c.UserInput{Username: "rdf-facts", DisplayName: "事实图用户",
		Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, &reader)
	policyPath := meta.URL + "/metadata/admin/policy"
	savePolicy := func(allowLink bool) {
		var policy c.PolicyRecord
		admin.request("GET", policyPath, nil, nil, 200, &policy)
		policy.Current.Rules = slices.DeleteFunc(policy.Current.Rules, func(rule c.PermissionRule) bool { return rule.RoleID == role.ID })
		add := func(operation, resource string, fields []string, filter *c.Expression) {
			policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", ResourceID: resource,
				Operation: operation, ReadFields: fields, RowFilter: filter})
		}
		add("definition.read", "*", nil, nil)
		for _, operation := range []string{"instance.query", "instance.read"} {
			add(operation, source, []string{name}, nil)
			add(operation, target, []string{amount, scope}, &c.Expression{Op: "eq", Field: scope, Value: raw("public")})
		}
		if allowLink {
			add("link.query", link, nil, nil)
			add("link.query", temporal, nil, nil)
			add("link.query", propertyLink, []string{note}, nil)
			policy.Current.Rules[len(policy.Current.Rules)-1].LinkPropertyScope = true
		}
		header := admin.request("PUT", policyPath, policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
		admin.request("POST", policyPath+"/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)
	}
	savePolicy(true)
	gateway := startPythonCLIGateway(t, accounts, meta, data)
	folder := t.TempDir()
	certificate := savePythonCLICertificate(t, folder, gateway)
	run := func(path, field, relation string) (string, error) {
		return runPythonCLI(ctx, python, "tools.ontology_facts", certificate, password, "--url", gateway.URL, "--tenant", tenant,
			"--username", "rdf-facts", "--category", category, "--iri-base", base, "--select", source, name,
			"--select", target, field, "--link", relation, "--output", path)
	}
	path := filepath.Join(folder, "facts.nt")
	if output, err := run(path, amount, link); err != nil {
		t.Fatalf("RDF facts export: %s", output)
	}
	content, err := os.ReadFile(path)
	graph := string(content)
	if err != nil || hidden == "" || strings.Contains(graph, hidden) || strings.Contains(graph, "不可披露的值") || strings.Contains(graph, secret) ||
		strings.Count(graph, "<"+base+"link/"+link+">") != 101 || strings.Count(graph, `"9007199254740993.001"^^<http://www.w3.org/2001/XMLSchema#decimal>`) != 101 ||
		strings.Count(graph, "\n") != 305 {
		t.Fatal("RDF fact pagination, precision or authorization mismatch")
	}
	history := filepath.Join(folder, "history.nt")
	if output, err := run(history, amount, temporal); err != nil {
		t.Fatalf("temporal RDF export failed: %s", output)
	}
	historical, err := os.ReadFile(history)
	if err != nil || strings.Contains(string(historical), hidden) ||
		strings.Count(string(historical), "<"+base+"edge/"+temporal+"/") != 6*101 ||
		strings.Count(string(historical), "2000-01-01T00:00:00.000001Z") != 101 {
		t.Fatal("temporal RDF pagination, scope or precision mismatch")
	}
	rejected := func(field, relation string) {
		t.Helper()
		blocked := filepath.Join(folder, "blocked.nt")
		if output, err := run(blocked, field, relation); err == nil || !strings.Contains(output, "HTTP 403") {
			t.Fatalf("expected rejected RDF export: %s", output)
		}
		if _, err := os.Stat(blocked); !os.IsNotExist(err) {
			t.Fatal("denied export left an output file")
		}
	}
	rejected(secret, link)
	blocked := filepath.Join(folder, "partial.nt")
	if output, err := run(blocked, amount, propertyLink); err == nil || !strings.Contains(output, "不可完整读取") {
		t.Fatal("partial relationship attribute grant should refuse the entire export")
	}
	if _, err := os.Stat(blocked); !os.IsNotExist(err) {
		t.Fatal("partial relationship grant left a fact file")
	}
	definitions := filepath.Join(folder, "partial-definitions.nt")
	if output, err := runPythonCLI(ctx, python, "tools.ontology_export", certificate, password, "--url", gateway.URL, "--tenant", tenant,
		"--username", "rdf-facts", "--category", category, "--iri-base", base, "--output", definitions); err == nil || !strings.Contains(output, "不可完整读取") {
		t.Fatal("partial property grant should reject the definition graph")
	}
	if _, err := os.Stat(definitions); !os.IsNotExist(err) {
		t.Fatal("partial property grant left a definition graph")
	}
	savePolicy(false)
	rejected(amount, link)
	rejected(amount, temporal)

	// A separate closed graph creates fresh IDs. No exported identity may
	// accidentally select an existing row, even when that UUID already exists.
	input := filepath.Join(folder, "copy.nt")
	graph = fmt.Sprintf(`<%[1]sinstance/%[2]s/%[3]s> <http://www.w3.org/1999/02/22-rdf-syntax-ns#type> <%[1]sschema/%[2]s> .
<%[1]sinstance/%[2]s/%[3]s> <%[1]sfield/%[2]s/%[4]s> "导入目录"^^<http://www.w3.org/2001/XMLSchema#string> .
<%[1]sinstance/%[5]s/%[6]s> <http://www.w3.org/1999/02/22-rdf-syntax-ns#type> <%[1]sschema/%[5]s> .
<%[1]sinstance/%[5]s/%[6]s> <%[1]sfield/%[5]s/%[7]s> "9007199254740993.123"^^<http://www.w3.org/2001/XMLSchema#decimal> .
<%[1]sinstance/%[5]s/%[6]s> <%[1]sfield/%[5]s/%[8]s> "private"^^<http://www.w3.org/2001/XMLSchema#string> .
<%[1]sinstance/%[5]s/%[6]s> <%[1]sfield/%[5]s/%[9]s> "合成资料"^^<http://www.w3.org/2001/XMLSchema#string> .
<%[1]sinstance/%[2]s/%[3]s> <%[1]slink/%[10]s> <%[1]sinstance/%[5]s/%[6]s> .
`, base, source, root.ID, name, target, hidden, amount, scope, secret, link)
	if err := os.WriteFile(input, []byte(graph), 0600); err != nil {
		t.Fatal(err)
	}
	batch := c.NewID()
	load := func(user, digest string) (string, error) {
		args := []string{input, "--url", gateway.URL, "--tenant", tenant, "--username", user, "--category", category, "--iri-base", base, "--batch", batch, "--select", source, name, "--select", target, amount, scope, secret, "--link", link}
		if digest != "" {
			args = append(args, "--apply", digest)
		}
		return runPythonCLI(ctx, python, "tools.ontology_load_facts", certificate, password, args...)
	}
	type report struct {
		Plan                string
		Objects, Links      int
		Committed, Replayed bool
	}
	check := func(user, digest string) report {
		output, err := load(user, digest)
		var result report
		if err != nil || json.Unmarshal([]byte(output), &result) != nil || result.Objects != 2 || result.Links != 1 || len(result.Plan) != 64 || result.Committed != (digest != "") {
			t.Fatalf("RDF import report: %s", output)
		}
		return result
	}
	preview := check("rdf-facts", "")
	if _, err := load("rdf-facts", preview.Plan); err == nil {
		t.Fatal("read-only account created facts")
	}
	preview = check("admin", "")
	if _, err := load("admin", "incorrect"); err == nil {
		t.Fatal("wrong preview digest accepted")
	}
	query := func() []c.Instance {
		var result c.QueryResult
		admin.request("POST", data.URL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: source}, Select: []string{name}, Page: c.Page{Limit: 10}}, nil, 200, &result)
		return result.Data
	}
	if rows := query(); len(rows) != 1 || rows[0].ID != root.ID {
		t.Fatal("preview or denied import mutated objects")
	}
	if check("admin", preview.Plan).Replayed || !check("admin", preview.Plan).Replayed {
		t.Fatal("RDF receipt replay")
	}
	rows := query()
	if len(rows) != 2 {
		t.Fatal("expected exactly one fresh root")
	}
	for _, row := range rows {
		if row.ID == root.ID {
			continue
		}
		var result c.QueryResult
		admin.request("POST", data.URL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: target}, Via: &c.LinkTraversal{LinkID: link, Direction: "out", InstanceID: row.ID}, Select: []string{amount}, Page: c.Page{Limit: 10}}, nil, 200, &result)
		if len(result.Data) != 1 || result.Data[0].ID == hidden || string(result.Data[0].Values[amount]) != `"9007199254740993.123"` {
			t.Fatal("imported edge, endpoint or decimal mismatch")
		}
	}
	t.Run("Mapped", func(t *testing.T) {
		python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
		if python == "" {
			t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
		}
		client := *admin
		client.t = t
		verifyMappedFacts(t, ctx, accounts, &client, meta, data, tenant, password, publish, python, reader, gateway.URL, certificate)
	})
}
