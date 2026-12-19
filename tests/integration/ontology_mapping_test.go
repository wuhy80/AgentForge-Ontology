package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

type graphSite struct {
	admin                                 *publicSecurityHTTP
	meta, data                            *httptest.Server
	tenant, password, origin, certificate string
}

type ontologyGraphReport struct {
	Plan                                   string
	URL, Tenant, CategoryID, UserID, Batch string
	Mapping, ETags                         map[string]string
	Objects, Links                         int
	Intervals, Unbounded                   int
	PropertyEdges, PropertyValues          int
	CanApply, Committed                    bool
	Replayed                               *bool
}

// Separate TLS origins and categories share the isolated test backend.
func verifyMappedFacts(t *testing.T, ctx context.Context, accounts *identity.Store, admin *publicSecurityHTTP,
	meta, data *httptest.Server, tenant, password string, publish func(c.Definition) c.CurrentDefinition,
	python string, reader c.User, origin, certificate string) {
	source := graphSite{admin, meta, data, tenant, password, origin, certificate}
	target := source
	gateway := startPythonCLIGateway(t, accounts, meta, data)
	target.origin = gateway.URL
	target.certificate = savePythonCLICertificate(t, t.TempDir(), gateway)
	if accounts.ConfigureAdditionalOrigins(origin, gateway.URL) != nil {
		t.Fatal("configure the two isolated graph origins")
	}
	verifyGraphTransfer(t, ctx, source, target, publish, python, reader)
}

func verifyGraphTransfer(t *testing.T, ctx context.Context, source, target graphSite,
	publish func(c.Definition) c.CurrentDefinition, python string, reader c.User) {
	t.Helper()
	const base = "https://example.test/mapped/"
	var category, group c.Organization
	var session c.Session
	target.admin.request("GET", target.meta.URL+"/metadata/auth/session", nil, nil, 200, &session)
	source.admin.request("POST", source.meta.URL+"/metadata/categories", map[string]string{"name": "实例映射源"}, nil, 201, &category)
	source.admin.request("POST", source.meta.URL+"/metadata/groups", map[string]string{"name": "来源", "categoryId": category.ID}, nil, 201, &group)
	create := func(d c.Definition) string {
		d.CategoryID, d.GroupID = category.ID, group.ID
		return publish(d).Definition.ID
	}
	// The same source field ID in unrelated schemas must stay owner-scoped.
	field := c.NewID()
	model := func(name string, property c.Property) string {
		return create(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{property}}})
	}
	number := c.Property{ID: field, Name: "编号", DataType: "int64", Required: true}
	other, value := number, "42"
	if source.tenant != target.tenant {
		other = c.Property{ID: field, Name: "金额", DataType: "decimal", Precision: 38, Scale: 10, Required: true}
		value = "9007199254740993.1234567891"
	}
	a, b := model("映射来源", number), model("映射目标", other)
	link := create(c.Definition{Kind: c.KindLink, Name: "映射指向", Link: &c.Link{SourceSchemaID: a, TargetSchemaID: b,
		ForwardName: "指向", ReverseName: "来自", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	timed := create(c.Definition{Kind: c.KindLink, Name: "映射有效归属", Link: &c.Link{SourceSchemaID: a, TargetSchemaID: b,
		ForwardName: "有效归属", ReverseName: "有效来源", Temporal: true, Cardinality: "N:1", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	instance := func(schema, value string) string {
		var row c.Instance
		source.admin.request("POST", source.data.URL+"/data/schemas/"+schema+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(),
			Values: map[string]json.RawMessage{field: raw(value)}}, nil, 201, &row)
		return row.ID
	}
	first, second := instance(a, "9007199254740993"), instance(b, value)
	source.admin.request("POST", source.data.URL+"/data/transactions", c.WriteTransactionRequest{IdempotencyKey: c.NewID(),
		Links: []c.TransactionLinkCreate{{ClientKey: "edge", LinkID: link, Source: c.TransactionEndpoint{ID: first}, Target: c.TransactionEndpoint{ID: second}}}}, nil, 200, nil)
	intervals := seedGraphIntervals(t, source, timed, first, second)
	propertyLink, props, originalPropertyEdge := seedOntologyProperties(t, source, create, a, b, first, second)
	folder := t.TempDir()
	defs, facts, receipt := filepath.Join(folder, "definitions.nt"), filepath.Join(folder, "facts.nt"), filepath.Join(folder, "import.jsonl")
	selectIDs := []string{"--select", a, field, "--select", b, field, "--link", link, "--link", timed}
	export := func(module, path string, extra ...string) {
		args := []string{"--url", source.origin, "--tenant", source.tenant, "--username", "admin", "--category", category.ID, "--iri-base", base, "--output", path}
		if output, err := runPythonCLI(ctx, python, module, source.certificate, source.password, append(args, extra...)...); err != nil {
			t.Fatalf("source export failed: %s", output)
		}
	}
	export("tools.ontology_export", defs)
	export("tools.ontology_facts", facts, selectIDs...)
	withProperties := append(slices.Clone(selectIDs), "--link", propertyLink)
	propertyFile := filepath.Join(folder, "properties.nt")
	export("tools.ontology_facts", propertyFile, withProperties...)
	exported, err := os.ReadFile(facts)
	if err != nil {
		t.Fatal("read temporal export")
	}
	for id := range intervals {
		if bytes.Count(exported, []byte("<"+base+"edge/"+timed+"/"+id+">")) != 6 {
			t.Fatal("temporal export lost a source edge identity")
		}
	}
	run := func(module string, args ...string) string {
		t.Helper()
		output, err := runPythonCLI(ctx, python, module, target.certificate, target.password, args...)
		if err != nil {
			t.Fatalf("%s failed during graph transfer (output redacted)", module)
		}
		return output
	}
	args := []string{defs, "--url", target.origin, "--tenant", target.tenant, "--username", "admin", "--category-name", "实例映射新分类",
		"--group-name", "新定义", "--managed-link", link, "--managed-link", timed, "--managed-link", propertyLink}
	var plan struct{ SHA256 string }
	var result struct {
		CategoryID string
		IDs        map[string]string
	}
	if json.Unmarshal([]byte(run("tools.ontology_import", args...)), &plan) != nil ||
		json.Unmarshal([]byte(run("tools.ontology_import", append(args, "--apply", plan.SHA256, "--receipt", receipt)...)), &result) != nil {
		t.Fatal("invalid target definition report")
	}
	const module = "tools.ontology_load_facts"
	load := func(user c.User, path string, selection []string) []string {
		return append([]string{path, "--url", target.origin, "--tenant", target.tenant, "--username", user.Username, "--user-id", user.ID,
			"--category", result.CategoryID, "--iri-base", base, "--batch", c.NewID(), "--definitions", defs, "--definition-receipt", receipt}, selection...)
	}
	disclosesValues := func(output string) bool {
		return strings.Contains(output, "9007199254740993") || strings.Contains(output, "-9223372036854775808") ||
			strings.Contains(output, "原样文本") || strings.Contains(output, `\u539f\u6837\u6587\u672c`) || strings.Contains(output, `"values"`)
	}
	check := func(args []string) ontologyGraphReport {
		t.Helper()
		output := run(module, args...)
		var out ontologyGraphReport
		if json.Unmarshal([]byte(output), &out) != nil || len(out.Plan) != 64 || out.Objects != 2 ||
			out.Intervals != len(intervals) || out.Unbounded != 1 || out.Batch != args[slices.Index(args, "--batch")+1] ||
			out.Committed != slices.Contains(args, "--apply") || (!out.Committed && out.Replayed != nil) || disclosesValues(output) {
			t.Fatal("invalid or unredacted graph import report")
		}
		if args[0] == propertyFile {
			if !out.CanApply || out.Links != 2+len(intervals) || out.PropertyEdges != 1 || out.PropertyValues != 4 {
				t.Fatal("expected two objects, one ordinary edge, three intervals and one property edge")
			}
		} else if out.Links != 1+len(intervals) || out.PropertyEdges != 0 || out.PropertyValues != 0 {
			t.Fatal("invalid ordinary and temporal graph report")
		}
		if slices.Contains(args, "--definition-receipt") && (out.URL != target.origin || out.Tenant != target.tenant ||
			out.CategoryID != result.CategoryID || out.UserID != args[slices.Index(args, "--user-id")+1]) {
			t.Fatal("invalid mapped target or user")
		}
		return out
	}
	reject := func(args []string, digest, reason string) {
		t.Helper()
		output, err := runPythonCLI(ctx, python, module, target.certificate, target.password, append(slices.Clone(args), "--apply", digest)...)
		if err == nil || !strings.Contains(output, reason) || disclosesValues(output) {
			t.Fatalf("expected redacted import rejection: %s", reason)
		}
	}
	if source.tenant == target.tenant {
		// Keep the original server-side transaction denial. Property graphs
		// additionally have an earlier client-side capability check.
		plain := load(reader, facts, selectIDs)
		reject(plain, check(plain).Plan, "事务未提交")
	}
	mappedArgs := load(session.User, propertyFile, withProperties)
	reject(mappedArgs, "wrong", "摘要")
	preview := check(mappedArgs)
	if source.tenant != target.tenant {
		for _, mismatch := range []struct{ option, replacement, reason string }{
			{"--url", source.origin, "发布计划不符"},
			{"--tenant", source.tenant, "发布计划不符"},
			{"--category", category.ID, "目标分类不符"},
		} {
			wrong := slices.Clone(mappedArgs)
			wrong[slices.Index(wrong, mismatch.option)+1] = mismatch.replacement
			reject(wrong, preview.Plan, mismatch.reason)
		}
	}
	x, y, edge := result.IDs[base+"schema/"+a], result.IDs[base+"schema/"+b], result.IDs[base+"link/"+link]
	newProperty := result.IDs[base+"link/"+propertyLink]
	if newProperty == propertyLink || newProperty == edge || newProperty == result.IDs[base+"link/"+timed] {
		t.Fatal("property Link was not independently rebound")
	}
	mappedProps := verifyOntologyPropertyPreview(t, target, base, propertyLink, newProperty, x, y, props, propertyFile, preview)
	if source.tenant == target.tenant {
		readerArgs := load(reader, propertyFile, withProperties)
		verifyOntologyPropertyRevocation(t, target, reader, newProperty, mappedProps,
			func() string { return check(readerArgs).Plan },
			func(plan, reason string) { reject(readerArgs, plan, reason) })
	}
	left, right := preview.Mapping[base+"field/"+a+"/"+field], preview.Mapping[base+"field/"+b+"/"+field]
	if result.CategoryID == category.ID || x == "" || y == "" || edge == "" || left == "" || right == "" ||
		x == a || y == b || link == edge || left == right || left == field || right == field || preview.Committed ||
		preview.Mapping[base+"schema/"+a] != x || preview.Mapping[base+"schema/"+b] != y || preview.Mapping[base+"link/"+link] != edge {
		t.Fatal("mapped identities were reused or lost")
	}
	var current c.CurrentDefinition
	target.admin.request("GET", target.meta.URL+"/metadata/definitions/"+edge, nil, nil, 200, &current)
	d := current.Definition
	if current.Status != "active" || d.ID != edge || d.TenantID != target.tenant || d.CategoryID != result.CategoryID ||
		d.Link == nil || d.Link.SourceSchemaID != x || d.Link.TargetSchemaID != y ||
		d.Link.StorageBinding == nil || d.Link.StorageBinding.Mode != "managed" {
		t.Fatal("target Link is not bound to the new graph")
	}
	newTimed := result.IDs[base+"link/"+timed]
	if newTimed == "" || newTimed == timed || newTimed == edge || preview.Mapping[base+"link/"+timed] != newTimed {
		t.Fatal("missing temporal Link mapping")
	}
	var temporal c.CurrentDefinition
	target.admin.request("GET", target.meta.URL+"/metadata/definitions/"+newTimed, nil, nil, 200, &temporal)
	relation := temporal.Definition.Link
	if temporal.Status != "active" || relation == nil || !relation.Temporal || relation.Cardinality != "N:1" ||
		relation.SourceSchemaID != x || relation.TargetSchemaID != y || relation.StorageBinding == nil || relation.StorageBinding.Mode != "managed" {
		t.Fatal("temporal Link metadata was not preserved")
	}
	query := func(schema, key string, via *c.LinkTraversal) []c.Instance {
		var rows c.QueryResult
		target.admin.request("POST", target.data.URL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: schema}, Via: via,
			Select: []string{key}, Page: c.Page{Limit: 10}}, nil, 200, &rows)
		if rows.HasMore || rows.NextCursor != "" {
			t.Fatal("unexpected extra page of graph objects")
		}
		return rows.Data
	}
	if len(query(x, left, nil))+len(query(y, right, nil)) != 0 {
		t.Fatal("preview or denied mapping mutated target")
	}
	// The two-object, five-edge graph is the only successful transaction
	// per destination. Inspect storage via public reads before AND after retry.
	applyGraph := func(args []string, plan ontologyGraphReport, read func() c.LinkInstance) {
		t.Helper()
		apply := append(slices.Clone(args), "--apply", plan.Plan)
		var initial c.LinkInstance
		for _, replay := range []bool{false, true} {
			out := check(apply)
			if out.Plan != plan.Plan || !out.Committed || out.Replayed == nil || *out.Replayed != replay ||
				!reflect.DeepEqual(out.Mapping, plan.Mapping) || !reflect.DeepEqual(out.ETags, plan.ETags) {
				t.Fatal("graph commit or replay differs from confirmed plan")
			}
			actual := read()
			if replay && !reflect.DeepEqual(actual, initial) {
				t.Fatal("replay changed the property edge, endpoints, ETag or persisted values")
			}
			initial = actual
		}
	}
	applyGraph(mappedArgs, preview, func() c.LinkInstance {
		rows, ends := query(x, left, nil), query(y, right, nil)
		if len(rows) != 1 || len(ends) != 1 || rows[0].ID == first || ends[0].ID == second ||
			!bytes.Equal(rows[0].Values[left], raw("9007199254740993")) || !bytes.Equal(ends[0].Values[right], raw(value)) {
			t.Fatal("mapped transaction object identity, count or precision mismatch")
		}
		targets := query(y, right, &c.LinkTraversal{LinkID: edge, Direction: "out", InstanceID: rows[0].ID})
		if len(targets) != 1 || targets[0].ID != ends[0].ID || !bytes.Equal(targets[0].Values[right], raw(value)) {
			t.Fatal("mapped edge endpoint mismatch")
		}
		checkGraphIntervals(t, target, newTimed, rows[0].ID, ends[0].ID, intervals)
		return readOntologyPropertyEdge(t, target, newProperty, rows[0].ID, ends[0].ID, originalPropertyEdge, mappedProps)
	})
	if source.tenant != target.tenant {
		export("tools.ontology_export", defs+".after")
		export("tools.ontology_facts", facts+".after", selectIDs...)
		export("tools.ontology_facts", propertyFile+".after", withProperties...)
		for _, path := range []string{defs, facts, propertyFile} {
			before, err := os.ReadFile(path)
			after, readErr := os.ReadFile(path + ".after")
			if err != nil || readErr != nil || len(before) == 0 || !bytes.Equal(before, after) {
				t.Fatal("transfer changed the exported source graph")
			}
		}
	} else {
		copyArgs := append([]string{propertyFile, "--url", source.origin, "--tenant", source.tenant, "--username", "admin",
			"--category", category.ID, "--iri-base", base, "--batch", c.NewID()}, withProperties...)
		copyPreview := check(copyArgs)
		verifyOntologyPropertyPreview(t, source, base, propertyLink, propertyLink, a, b, props, propertyFile, copyPreview)
		if len(query(a, field, nil)) != 1 || len(query(b, field, nil)) != 1 {
			t.Fatal("local preview created graph objects")
		}
		fresh := func(schema, previous string) string {
			rows := query(schema, field, nil)
			if len(rows) != 2 || (rows[0].ID == previous) == (rows[1].ID == previous) {
				t.Fatal("expected exactly one new object after temporal copy replay")
			}
			if rows[0].ID == previous {
				return rows[1].ID
			}
			return rows[0].ID
		}
		applyGraph(copyArgs, copyPreview, func() c.LinkInstance {
			from, to := fresh(a, first), fresh(b, second)
			targets := query(b, field, &c.LinkTraversal{LinkID: link, Direction: "out", InstanceID: from})
			if len(targets) != 1 || targets[0].ID != to || !bytes.Equal(targets[0].Values[field], raw(value)) {
				t.Fatal("copied ordinary edge does not join the two fresh objects")
			}
			checkGraphIntervals(t, source, timed, from, to, intervals)
			return readOntologyPropertyEdge(t, source, propertyLink, from, to, originalPropertyEdge, props)
		})
	}
}
