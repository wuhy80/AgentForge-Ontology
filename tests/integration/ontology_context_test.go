package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

var scopedRelations = []topologyRelation{
	{name: "范围树", kind: "tree", cardinality: "1:N"},
	{name: "范围图", kind: "dag", cardinality: "N:M"},
}

// Both contexts contain 乙→丙 in the tree. The reverse of 甲→乙 is
// valid only in the other context, on both the tree and the DAG.
var scopedArcs = []scopedKey{
	{"范围树", "东", "甲", "乙"}, {"范围树", "东", "乙", "丙"},
	{"范围树", "西", "乙", "甲"}, {"范围树", "西", "乙", "丙"},
	{"范围图", "东", "甲", "乙"}, {"范围图", "东", "甲", "丙"}, {"范围图", "东", "乙", "丙"},
	{"范围图", "西", "乙", "甲"}, {"范围图", "西", "丙", "甲"},
}

type scopedModel struct {
	topologyModel
	scope, scopeField string
}

func (m scopedModel) definition(r topologyRelation) *c.Link {
	link := r.definition(m.schema)
	link.ContextSchemaID = m.scope
	return link
}

func (m scopedModel) selection() []string {
	args := []string{"--select", m.schema, m.field, "--select", m.scope, m.scopeField}
	for _, r := range scopedRelations {
		args = append(args, "--link", m.links[r.name])
	}
	return args
}

func seedScopedGraph(t *testing.T, site graphSite) scopedModel {
	t.Helper()
	var cat, group c.Organization
	site.admin.request("POST", site.meta.URL+"/metadata/categories", map[string]string{"name": "上下文交换源"}, nil, 201, &cat)
	site.admin.request("POST", site.meta.URL+"/metadata/groups", map[string]string{"name": "范围分组", "categoryId": cat.ID}, nil, 201, &group)
	publish := func(d c.Definition) string {
		t.Helper()
		d.CategoryID, d.GroupID = cat.ID, group.ID
		var draft c.CurrentDefinition
		path := site.meta.URL + "/metadata/definitions"
		h := site.admin.request("POST", path, d, nil, 201, &draft)
		site.admin.request("POST", path+"/"+draft.Definition.ID+"/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
		return draft.Definition.ID
	}
	ids := map[string]string{}
	model := func(name string, labels ...string) (string, string) {
		t.Helper()
		field := c.NewID()
		schema := publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{{ID: field, Name: "名称", DataType: "string", Required: true}}}})
		for _, label := range labels {
			var row c.Instance
			site.admin.request("POST", site.data.URL+"/data/schemas/"+schema+"/instances", c.WriteRequest{
				IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw(label)}}, nil, 201, &row)
			ids[label] = row.ID
		}
		return schema, field
	}
	m := scopedModel{topologyModel: topologyModel{category: cat.ID, links: map[string]string{}}}
	m.schema, m.field = model("范围节点", "甲", "乙", "丙")
	m.scope, m.scopeField = model("范围上下文", "东", "西")
	for _, r := range scopedRelations {
		m.links[r.name] = publish(c.Definition{Kind: c.KindLink, Name: r.name, Link: m.definition(r)})
	}
	for _, a := range scopedArcs {
		site.admin.request("POST", site.data.URL+"/data/links/"+m.links[a.link]+"/instances",
			c.LinkWriteRequest{ContextID: ids[a.scope], SourceID: ids[a.from], TargetID: ids[a.to]}, nil, 201, nil)
	}
	return m
}

type scopedKey struct{ link, scope, from, to string }
type scopedGraph struct {
	rows  map[string]c.Instance
	edges map[scopedKey]c.LinkInstance
}

func readScopedGraph(t *testing.T, site graphSite, m scopedModel) scopedGraph {
	t.Helper()
	// Read nodes and contexts without unscoped Link requests.
	nodes := readTopologyState(t, site, topologyModel{schema: m.schema, field: m.field}).rows
	contexts := readTopologyState(t, site, topologyModel{schema: m.scope, field: m.scopeField}).rows
	g := scopedGraph{rows: maps.Clone(nodes)}
	maps.Copy(g.rows, contexts)
	for _, direction := range []string{"out", "in"} {
		edges := map[scopedKey]c.LinkInstance{}
		seen := map[string]bool{}
		for _, link := range m.links {
			for scope := range contexts {
				path := site.data.URL + "/data/links/" + link + "/instances?limit=10&contextId=" + scope + "&direction=" + direction
				for anchor := range nodes {
					var page struct {
						Data             []c.LinkInstance
						HasMore          bool
						NextCursor, AsOf string
						ReadableFields   []string
					}
					site.admin.request("GET", path+"&instanceId="+anchor, nil, nil, 200, &page)
					if page.HasMore || page.NextCursor != "" || page.AsOf != "" || len(page.ReadableFields) != 0 {
						t.Fatal("unexpected scoped page metadata")
					}
					for _, e := range page.Data {
						k := scopedKey{link, scope, e.SourceID, e.TargetID}
						if e.ID == "" || seen[e.ID] || edges[k].ID != "" || e.ETag == "" || e.LinkID != link || e.ContextID != scope ||
							len(e.Values) != 0 || e.ValidFrom != "" || e.ValidTo != "" || nodes[k.from].ID == "" || nodes[k.to].ID == "" ||
							direction == "out" && k.from != anchor || direction == "in" && k.to != anchor {
							t.Fatal("duplicate, malformed or out-of-scope edge")
						}
						edges[k], seen[e.ID] = e, true
					}
				}
			}
		}
		if direction == "in" && !reflect.DeepEqual(edges, g.edges) {
			t.Fatal("scoped inbound and outbound reads differ")
		}
		g.edges = edges
	}
	return g
}

func checkScopedCopy(t *testing.T, m scopedModel, src, before, after scopedGraph) map[string]string {
	t.Helper()
	if len(after.rows) != len(before.rows)+5 || len(after.edges) != len(before.edges)+len(scopedArcs) {
		t.Fatal("expected three nodes, two contexts and one new set of scoped edges")
	}
	for id, row := range before.rows {
		if !reflect.DeepEqual(after.rows[id], row) {
			t.Fatal("existing node or context changed")
		}
	}
	ids := map[string]string{}
	for id, row := range after.rows {
		if before.rows[id].ID != "" {
			continue
		}
		field := m.field
		if row.SchemaID == m.scope {
			field = m.scopeField
		}
		var label string
		if src.rows[id].ID != "" || json.Unmarshal(row.Values[field], &label) != nil || ids[label] != "" {
			t.Fatal("duplicate value or reused identity")
		}
		ids[label] = id
	}
	used := map[string]bool{}
	for _, e := range src.edges {
		used[e.ID] = true
	}
	for k, e := range before.edges {
		if !reflect.DeepEqual(after.edges[k], e) {
			t.Fatal("existing scoped edge changed")
		}
	}
	for _, a := range scopedArcs {
		e := after.edges[scopedKey{m.links[a.link], ids[a.scope], ids[a.from], ids[a.to]}]
		if e.ID == "" || used[e.ID] {
			t.Fatalf("%s/%s: missing edge in fresh context or reused edge identity", a.link, a.scope)
		}
	}
	return ids
}

func scopedContextTriple(e c.LinkInstance, schema, scope string) string {
	return "<" + topologyBase + "edge/" + e.LinkID + "/" + e.ID + "> <" + topologyBase + "vocab/context> <" + topologyBase + "instance/" + schema + "/" + scope + "> .\n"
}

func checkScopedRDF(t *testing.T, m scopedModel, g scopedGraph, defs, facts string) {
	t.Helper()
	if strings.Count(facts, "\n") != 2*len(g.rows)+7*len(g.edges) {
		t.Fatal("expected seven statements per scoped edge")
	}
	for _, r := range scopedRelations {
		link := "<" + topologyBase + "link/" + m.links[r.name] + ">"
		kind := " <" + topologyBase + "vocab/topology> " + strconv.Quote(r.kind)
		card := " <" + topologyBase + "vocab/topologyCardinality> " + strconv.Quote(r.cardinality)
		if !strings.Contains(defs, link+" <"+topologyBase+"vocab/context> <"+topologyBase+"schema/"+m.scope+"> .\n") ||
			!strings.Contains(defs, link+kind+" .\n") || !strings.Contains(defs, link+card+" .\n") {
			t.Fatalf("%s: missing context model, topology or cardinality", r.name)
		}
		for k, e := range g.edges {
			if k.link != m.links[r.name] {
				continue
			}
			s := "<" + topologyBase + "edge/" + e.LinkID + "/" + e.ID + ">"
			for _, line := range []string{s + " <" + topologyRDF + "type> <" + topologyRDF + "Statement> .\n",
				s + " <" + topologyRDF + "subject> <" + topologyBase + "instance/" + m.schema + "/" + k.from + "> .\n",
				s + " <" + topologyRDF + "predicate> " + link + " .\n", topologyObject(m.topologyModel, e, k.to) + "\n",
				s + kind + topologyString + " .\n", s + card + topologyString + " .\n", scopedContextTriple(e, m.scope, k.scope)} {
				if strings.Count(facts, line) != 1 {
					t.Fatalf("%s: incorrect scoped RDF statement", r.name)
				}
			}
		}
	}
}

func scopedMapping(t *testing.T, target graphSite, src scopedModel, result topologyImportResult, p ontologyGraphReport) scopedModel {
	t.Helper()
	dst := scopedModel{topologyModel: topologyModel{category: result.CategoryID, links: map[string]string{}}}
	current := func(kind, old string) c.Definition {
		t.Helper()
		iri := topologyBase + kind + "/" + old
		id := result.IDs[iri]
		if id == "" || id == old || p.Mapping[iri] != id {
			t.Fatal("invalid scoped mapping")
		}
		var rec c.CurrentDefinition
		target.admin.request("GET", target.meta.URL+"/metadata/definitions/"+id, nil, nil, 200, &rec)
		d := rec.Definition
		if rec.Status != "active" || rec.ETag == "" || p.ETags[id] != rec.ETag || d.ID != id || d.TenantID != target.tenant ||
			d.CategoryID != dst.category || d.GroupID != result.GroupID {
			t.Fatal("scoped publication differs from receipt")
		}
		return d
	}
	model := func(old, field string) (string, string) {
		t.Helper()
		d := current("schema", old)
		key := p.Mapping[topologyBase+"field/"+old+"/"+field]
		if key == "" || key == field || d.Schema == nil || len(d.Schema.Properties) != 1 || d.Schema.Properties[0].ID != key {
			t.Fatal("invalid scoped field mapping")
		}
		return d.ID, key
	}
	dst.schema, dst.field = model(src.schema, src.field)
	dst.scope, dst.scopeField = model(src.scope, src.scopeField)
	for _, r := range scopedRelations {
		d := current("link", src.links[r.name])
		if d.Name != r.name || !reflect.DeepEqual(d.Link, dst.definition(r)) {
			t.Fatalf("%s: context binding or topology changed", r.name)
		}
		dst.links[r.name] = d.ID
	}
	return dst
}

// Run separately with four fresh security_graph_ stores. The source only
// uses existing context IDs. Both copies must create their own contexts.
func TestOntologyContextGraphTransfer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	source, target, python := openIndependentGraphSites(t, ctx)
	var session c.Session
	target.admin.request("GET", target.meta.URL+"/metadata/auth/session", nil, nil, 200, &session)
	var caps struct{ TransactionLinkContextRefs bool }
	target.admin.request("GET", target.data.URL+"/data/capabilities", nil, nil, 200, &caps)
	if !caps.TransactionLinkContextRefs {
		t.Fatal("missing transactionLinkContextRefs capability")
	}
	src := seedScopedGraph(t, source)
	original := readScopedGraph(t, source, src)
	ids := checkScopedCopy(t, src, scopedGraph{}, scopedGraph{}, original)

	dir := t.TempDir()
	run := func(site graphSite, module string, args []string) string {
		t.Helper()
		out, err := runPythonCLI(ctx, python, module, site.certificate, site.password, args...)
		if err != nil {
			t.Fatalf("%s failed during context transfer (output redacted)", module)
		}
		return out
	}
	reject := func(name, module string, args []string) {
		t.Helper()
		out, err := runPythonCLI(ctx, python, module, target.certificate, target.password, args...)
		var exit *exec.ExitError
		if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 || strings.Contains(out, "Traceback") {
			t.Fatalf("%s: expected controlled rejection from %s", name, module)
		}
	}
	export := func(site graphSite, m scopedModel, module, path string, extra ...string) string {
		t.Helper()
		args := []string{"--url", site.origin, "--tenant", site.tenant, "--username", "admin", "--category", m.category, "--iri-base", topologyBase, "--output", path}
		run(site, module, append(args, extra...))
		data, err := os.ReadFile(path)
		if err != nil || len(data) == 0 {
			t.Fatal("missing scoped graph export")
		}
		return string(data)
	}
	fixture := func(name, text string) string {
		t.Helper()
		path := filepath.Join(dir, name+".nt")
		if os.WriteFile(path, []byte(text), 0600) != nil {
			t.Fatalf("could not write %s fixture", name)
		}
		return path
	}
	const exportDefs, exportFacts = "tools.ontology_export", "tools.ontology_facts"
	const importDefs, loadFacts = "tools.ontology_import", "tools.ontology_load_facts"
	defs, facts, receipt := filepath.Join(dir, "definitions.nt"), filepath.Join(dir, "facts.nt"), filepath.Join(dir, "receipt.jsonl")
	defText := export(source, src, exportDefs, defs)
	factText := export(source, src, exportFacts, facts, src.selection()...)
	checkScopedRDF(t, src, original, defText, factText)
	args := []string{defs, "--url", target.origin, "--tenant", target.tenant, "--username", "admin", "--category-name", "上下文交换目标", "--group-name", "导入范围"}
	for _, r := range scopedRelations {
		args = append(args, "--managed-link", src.links[r.name])
	}
	reject("implicit storage", importDefs, args[:len(args)-2])
	legacy := slices.Clone(args)
	lines := slices.DeleteFunc(strings.Split(defText, "\n"), func(line string) bool { return strings.Contains(line, "<"+topologyBase+"vocab/topology") })
	legacy[0] = fixture("legacy", strings.Join(lines, "\n"))
	run(target, "tools.ontology_check", legacy[:1])
	reject("display-only context", importDefs, legacy)
	var plan struct{ SHA256 string }
	var result topologyImportResult
	if json.Unmarshal([]byte(run(target, importDefs, args)), &plan) != nil || len(plan.SHA256) != 64 ||
		json.Unmarshal([]byte(run(target, importDefs, append(args, "--apply", plan.SHA256, "--receipt", receipt))), &result) != nil ||
		len(result.IDs) != 4 || result.CategoryID == "" || result.CategoryID == src.category || result.GroupID == "" {
		t.Fatal("invalid scoped publication")
	}

	type report struct {
		ontologyGraphReport
		ContextEdges, TreeEdges, DagEdges int
	}
	load := func(path string, m scopedModel, extra ...string) []string {
		base := []string{path, "--url", target.origin, "--tenant", target.tenant, "--username", "admin", "--category", result.CategoryID, "--iri-base", topologyBase, "--batch", c.NewID()}
		return append(append(base, m.selection()...), extra...)
	}
	check := func(args []string) report {
		t.Helper()
		var out report
		if json.Unmarshal([]byte(run(target, loadFacts, args)), &out) != nil || len(out.Plan) != 64 ||
			out.Batch != args[slices.Index(args, "--batch")+1] || out.Objects != 5 || out.Links != len(scopedArcs) ||
			out.ContextEdges != out.Links || out.TreeEdges != 4 || out.DagEdges != 5 || out.PropertyEdges != 0 || out.Intervals != 0 ||
			out.Committed != slices.Contains(args, "--apply") || (out.Replayed != nil) != out.Committed {
			t.Fatal("incorrect scoped counts or transaction status")
		}
		return out
	}
	mapped := load(facts, src, "--definitions", defs, "--definition-receipt", receipt, "--user-id", session.User.ID)
	preview := check(mapped)
	if preview.URL != target.origin || preview.Tenant != target.tenant || preview.CategoryID != result.CategoryID ||
		preview.UserID != session.User.ID || len(preview.Mapping) != 6 || len(preview.ETags) != 4 {
		t.Fatal("incomplete scoped preview mapping")
	}
	dst := scopedMapping(t, target, src, result, preview.ontologyGraphReport)

	pos := slices.Index(mapped, src.scope)
	reject("unselected context model", loadFacts, slices.Delete(slices.Clone(mapped), pos-1, pos+2))
	// Moving just the reverse edge to 东 closes a cycle without breaking
	// endpoint cardinality or introducing a duplicate.
	for _, r := range scopedRelations {
		edge := original.edges[scopedKey{src.links[r.name], ids["西"], ids["乙"], ids["甲"]}]
		line := scopedContextTriple(edge, src.scope, ids["西"])
		for name, replacement := range map[string]string{
			"missing":     "",
			"undeclared":  scopedContextTriple(edge, src.scope, c.NewID()),
			"wrong-model": scopedContextTriple(edge, src.schema, ids["甲"]),
			"cycle":       scopedContextTriple(edge, src.scope, ids["东"]),
		} {
			bad := slices.Clone(mapped)
			bad[0] = fixture(r.kind+"-"+name, strings.Replace(factText, line, replacement, 1))
			reject(r.kind+" "+name, loadFacts, bad)
		}
	}
	apply := func(args []string, p report, before scopedGraph) scopedGraph {
		t.Helper()
		args = append(slices.Clone(args), "--apply", p.Plan)
		commit := func(replay bool) scopedGraph {
			t.Helper()
			out := check(args)
			if out.Plan != p.Plan || out.Replayed == nil || *out.Replayed != replay ||
				!reflect.DeepEqual(out.Mapping, p.Mapping) || !reflect.DeepEqual(out.ETags, p.ETags) {
				t.Fatal("commit or replay differs from scoped preview")
			}
			return readScopedGraph(t, target, dst)
		}
		first := commit(false)
		fresh := checkScopedCopy(t, dst, original, before, first)
		for _, r := range scopedRelations {
			var problem c.Error
			target.admin.request("POST", target.data.URL+"/data/links/"+dst.links[r.name]+"/instances",
				c.LinkWriteRequest{ContextID: fresh["东"], SourceID: fresh["丙"], TargetID: fresh["甲"]}, nil, 409, &problem)
			if problem.Code != "link_topology_conflict" {
				t.Fatalf("%s: expected scoped cycle rejection", r.name)
			}
		}
		if !reflect.DeepEqual(commit(true), first) {
			t.Fatal("cycle rejection or replay changed the scoped graph")
		}
		return first
	}
	empty := readScopedGraph(t, target, dst)
	if len(empty.rows) != 0 {
		t.Fatal("preview created objects")
	}
	first := apply(mapped, preview, empty)
	localPath := filepath.Join(dir, "local.nt")
	localDefs := export(target, dst, exportDefs, defs+".local")
	localFacts := export(target, dst, exportFacts, localPath, dst.selection()...)
	checkScopedRDF(t, dst, first, localDefs, localFacts)
	local := load(localPath, dst)
	localPreview := check(local)
	if !reflect.DeepEqual(readScopedGraph(t, target, dst), first) {
		t.Fatal("local preview changed the mapped graph")
	}
	apply(local, localPreview, first)
	if !reflect.DeepEqual(readScopedGraph(t, source, src), original) ||
		export(source, src, exportDefs, defs+".after") != defText || export(source, src, exportFacts, facts+".after", src.selection()...) != factText {
		t.Fatal("context transfer changed source definitions, objects, scoped edges or ETags")
	}
}
