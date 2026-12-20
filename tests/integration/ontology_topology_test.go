package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const topologyBase = "https://example.test/topology/"

type topologyRelation struct {
	name, kind, cardinality string
	pairs                   [][2]string
}

// A diamond needs both fan-out and fan-in. The reverse chain also makes
// the union cyclic, although each individual Link is acyclic.
var topologyRelations = []topologyRelation{
	{"单链树", "tree", "1:1", [][2]string{{"甲", "乙"}, {"乙", "丙"}}},
	{"分支树", "tree", "1:N", [][2]string{{"甲", "乙"}, {"甲", "丙"}, {"乙", "丁"}}},
	{"反向链", "dag", "1:1", [][2]string{{"丙", "乙"}, {"乙", "甲"}}},
	{"分支图", "dag", "1:N", [][2]string{{"甲", "乙"}, {"甲", "丙"}}},
	{"汇合图", "dag", "N:1", [][2]string{{"乙", "丁"}, {"丙", "丁"}}},
	{"菱形图", "dag", "N:M", [][2]string{{"甲", "乙"}, {"甲", "丙"}, {"乙", "丁"}, {"丙", "丁"}}},
}

func (r topologyRelation) definition(schema string) *c.Link {
	return &c.Link{SourceSchemaID: schema, TargetSchemaID: schema, ForwardName: r.name + "后继", ReverseName: r.name + "前驱",
		Topology: r.kind, Cardinality: r.cardinality, OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}
}

type topologyModel struct {
	category, schema, field string
	links                   map[string]string
}

func (m topologyModel) selection() []string {
	args := []string{"--select", m.schema, m.field}
	for _, r := range topologyRelations {
		args = append(args, "--link", m.links[r.name])
	}
	return args
}

type topologyArc struct{ link, from, to string }
type topologyState struct {
	rows  map[string]c.Instance
	edges map[topologyArc]c.LinkInstance
}

func seedTopologyGraph(t *testing.T, site graphSite) (topologyModel, map[string]string, topologyState) {
	t.Helper()
	var cat, group c.Organization
	site.admin.request("POST", site.meta.URL+"/metadata/categories", map[string]string{"name": "拓扑交换源"}, nil, 201, &cat)
	site.admin.request("POST", site.meta.URL+"/metadata/groups", map[string]string{"name": "拓扑分组", "categoryId": cat.ID}, nil, 201, &group)
	publish := func(d c.Definition) string {
		t.Helper()
		d.CategoryID, d.GroupID = cat.ID, group.ID
		var draft c.CurrentDefinition
		path := site.meta.URL + "/metadata/definitions"
		headers := site.admin.request("POST", path, d, nil, 201, &draft)
		site.admin.request("POST", path+"/"+draft.Definition.ID+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		return draft.Definition.ID
	}
	m := topologyModel{category: cat.ID, field: c.NewID(), links: map[string]string{}}
	m.schema = publish(c.Definition{Kind: c.KindSchema, Name: "拓扑节点", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
		Properties: []c.Property{{ID: m.field, Name: "节点名", DataType: "string", Required: true}}}})
	nodes := map[string]string{}
	state := topologyState{map[string]c.Instance{}, map[topologyArc]c.LinkInstance{}}
	for _, label := range []string{"甲", "乙", "丙", "丁"} {
		var row c.Instance
		site.admin.request("POST", site.data.URL+"/data/schemas/"+m.schema+"/instances", c.WriteRequest{
			IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{m.field: raw(label)}}, nil, 201, &row)
		nodes[label], state.rows[row.ID] = row.ID, row
	}
	for _, r := range topologyRelations {
		id := publish(c.Definition{Kind: c.KindLink, Name: r.name, Link: r.definition(m.schema)})
		m.links[r.name] = id
		for _, pair := range r.pairs {
			key := topologyArc{id, nodes[pair[0]], nodes[pair[1]]}
			var edge c.LinkInstance
			site.admin.request("POST", site.data.URL+"/data/links/"+id+"/instances",
				c.LinkWriteRequest{SourceID: key.from, TargetID: key.to}, nil, 201, &edge)
			state.edges[key] = edge
		}
	}
	return m, nodes, state
}

// Read every anchor, including roots and leaves. A traversal returning just
// the expected positive matches could hide duplicate or cross-copy edges.
func readTopologyState(t *testing.T, site graphSite, m topologyModel) topologyState {
	t.Helper()
	var rows c.QueryResult
	site.admin.request("POST", site.data.URL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: m.schema},
		Select: []string{m.field}, Page: c.Page{Limit: 10}}, nil, 200, &rows)
	state := topologyState{rows: map[string]c.Instance{}}
	for _, row := range rows.Data {
		if row.ID == "" || row.ETag == "" || row.SchemaID != m.schema || len(row.Values) != 1 || row.Values[m.field] == nil {
			t.Fatal("invalid topology node")
		}
		state.rows[row.ID] = row
	}
	if rows.HasMore || rows.NextCursor != "" || len(state.rows) != len(rows.Data) {
		t.Fatal("duplicate or truncated topology nodes")
	}
	for _, direction := range []string{"out", "in"} {
		edges := map[topologyArc]c.LinkInstance{}
		seen := map[string]bool{}
		for name, link := range m.links {
			for anchor := range state.rows {
				var page struct {
					Data             []c.LinkInstance
					AsOf, NextCursor string
					HasMore          bool
					ReadableFields   []string
				}
				site.admin.request("GET", site.data.URL+"/data/links/"+link+"/instances?limit=10&direction="+direction+"&instanceId="+anchor, nil, nil, 200, &page)
				if page.HasMore || page.NextCursor != "" || page.AsOf != "" || len(page.ReadableFields) != 0 {
					t.Fatalf("%s: unexpected topology page metadata", name)
				}
				for _, edge := range page.Data {
					key := topologyArc{link, edge.SourceID, edge.TargetID}
					if edge.ID == "" || seen[edge.ID] || edges[key].ID != "" || edge.LinkID != link || edge.ETag == "" ||
						edge.ContextID != "" || edge.ValidFrom != "" || edge.ValidTo != "" || len(edge.Values) != 0 ||
						direction == "out" && key.from != anchor || direction == "in" && key.to != anchor {
						t.Fatalf("%s: duplicate or malformed %s edge", name, direction)
					}
					seen[edge.ID], edges[key] = true, edge
				}
			}
		}
		if direction == "in" && !reflect.DeepEqual(state.edges, edges) {
			t.Fatal("outgoing and incoming topology facts differ")
		}
		state.edges = edges
	}
	return state
}

func checkTopologyCopy(t *testing.T, m topologyModel, source, before, after topologyState) map[string]string {
	t.Helper()
	if len(after.rows) != len(before.rows)+len(source.rows) || len(after.edges) != len(before.edges)+len(source.edges) {
		t.Fatal("expected exactly one new topology graph")
	}
	for id, old := range before.rows {
		if !reflect.DeepEqual(after.rows[id], old) {
			t.Fatal("local copy modified an existing node")
		}
	}
	nodes := map[string]string{}
	for id, row := range after.rows {
		if _, old := before.rows[id]; old {
			continue
		}
		var label string
		if source.rows[id].ID != "" || json.Unmarshal(row.Values[m.field], &label) != nil || nodes[label] != "" {
			t.Fatal("source node identity reused or node value duplicated")
		}
		nodes[label] = id
	}
	used := map[string]bool{}
	for _, old := range source.edges {
		used[old.ID] = true
	}
	for key, old := range before.edges {
		if !reflect.DeepEqual(after.edges[key], old) {
			t.Fatal("local copy modified an existing edge")
		}
		used[old.ID] = true
	}
	for _, r := range topologyRelations {
		for _, pair := range r.pairs {
			key := topologyArc{m.links[r.name], nodes[pair[0]], nodes[pair[1]]}
			if key.from == "" || key.to == "" || after.edges[key].ID == "" || used[after.edges[key].ID] {
				t.Fatalf("%s: missing directed edge between fresh nodes or reused edge identity", r.name)
			}
		}
	}
	return nodes
}

const (
	topologyRDF    = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	topologyString = "^^<http://www.w3.org/2001/XMLSchema#string>"
)

func topologyObject(m topologyModel, edge c.LinkInstance, target string) string {
	return fmt.Sprintf("<%sedge/%s/%s> <%sobject> <%sinstance/%s/%s> .", topologyBase, edge.LinkID, edge.ID, topologyRDF, topologyBase, m.schema, target)
}

func checkTopologyRDF(t *testing.T, m topologyModel, state topologyState, definitions, facts string) {
	t.Helper()
	for _, term := range []string{"topology", "topologyCardinality"} {
		declaration := "<" + topologyBase + "vocab/" + term + "> <" + topologyRDF + "type> <http://www.w3.org/2002/07/owl#AnnotationProperty> .\n"
		if strings.Count(definitions, declaration) != 1 {
			t.Fatalf("missing or duplicate %s annotation declaration", term)
		}
	}
	var want []string
	for id, row := range state.rows {
		node := "<" + topologyBase + "instance/" + m.schema + "/" + id + ">"
		want = append(want, node+" <"+topologyRDF+"type> <"+topologyBase+"schema/"+m.schema+"> .",
			node+" <"+topologyBase+"field/"+m.schema+"/"+m.field+"> "+string(row.Values[m.field])+topologyString+" .")
	}
	for _, r := range topologyRelations {
		id := m.links[r.name]
		link := "<" + topologyBase + "link/" + id + ">"
		kind := fmt.Sprintf(" <%svocab/topology> %q", topologyBase, r.kind)
		card := fmt.Sprintf(" <%svocab/topologyCardinality> %q", topologyBase, r.cardinality)
		if strings.Count(definitions, link+kind+" .\n") != 1 || strings.Count(definitions, link+card+" .\n") != 1 {
			t.Fatalf("%s: missing plain topology annotations", r.name)
		}
		for key, edge := range state.edges {
			if key.link != id {
				continue
			}
			subject := "<" + topologyBase + "edge/" + id + "/" + edge.ID + ">"
			want = append(want, subject+" <"+topologyRDF+"type> <"+topologyRDF+"Statement> .",
				subject+" <"+topologyRDF+"subject> <"+topologyBase+"instance/"+m.schema+"/"+key.from+"> .",
				subject+" <"+topologyRDF+"predicate> "+link+" .", topologyObject(m, edge, key.to),
				subject+kind+topologyString+" .", subject+card+topologyString+" .")
		}
	}
	slices.Sort(want)
	if facts != strings.Join(want, "\n")+"\n" {
		t.Fatal("expected only the selected nodes and six exact triples per topology edge")
	}
}

type topologyImportResult struct {
	CategoryID, GroupID string
	IDs                 map[string]string
}

func checkTopologyMapping(t *testing.T, target graphSite, userID string, src topologyModel, result topologyImportResult, preview ontologyGraphReport) topologyModel {
	t.Helper()
	fieldIRI := topologyBase + "field/" + src.schema + "/" + src.field
	dst := topologyModel{category: result.CategoryID, schema: result.IDs[topologyBase+"schema/"+src.schema],
		field: preview.Mapping[fieldIRI], links: map[string]string{}}
	if preview.URL != target.origin || preview.Tenant != target.tenant || preview.UserID != userID || preview.CategoryID != dst.category ||
		dst.field == "" || dst.field == src.field || len(preview.Mapping) != len(result.IDs)+1 || len(preview.ETags) != len(result.IDs) {
		t.Fatal("mapped preview does not pin the target and its definitions")
	}
	current := func(kind, old string) c.Definition {
		t.Helper()
		iri := topologyBase + kind + "/" + old
		id := result.IDs[iri]
		if id == "" || id == old || preview.Mapping[iri] != id {
			t.Fatal("missing or reused target identity")
		}
		var record c.CurrentDefinition
		target.admin.request("GET", target.meta.URL+"/metadata/definitions/"+id, nil, nil, 200, &record)
		d := record.Definition
		if record.Status != "active" || record.ETag == "" || record.ETag != preview.ETags[id] || d.ID != id || d.TenantID != target.tenant ||
			d.CategoryID != dst.category || d.GroupID != result.GroupID {
			t.Fatal("target definition differs from published mapping")
		}
		return d
	}
	model := current("schema", src.schema)
	if model.Schema == nil || len(model.Schema.Properties) != 1 || model.Schema.Properties[0].ID != dst.field {
		t.Fatal("node field mapping mismatch")
	}
	for _, r := range topologyRelations {
		d := current("link", src.links[r.name])
		if d.Name != r.name || !reflect.DeepEqual(d.Link, r.definition(dst.schema)) {
			t.Fatalf("%s: topology, cardinality, direction or storage changed", r.name)
		}
		dst.links[r.name] = d.ID
	}
	return dst
}

// As with TestOntologyIndependentGraphTransfer, run separately with four
// fresh security_graph_ databases. Only the destination receives imports.
func TestOntologyTopologyGraphTransfer(t *testing.T) {
	dsns := [4]string{os.Getenv("ONTOLOGY_TEST_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_DSN"),
		os.Getenv("ONTOLOGY_TEST_TARGET_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_TARGET_DATA_DSN")}
	if dsns[2] == "" && dsns[3] == "" {
		t.Skip("set both ONTOLOGY_TEST_TARGET_*_DSN variables for independent topology transfer")
	}
	opa, python := os.Getenv("ONTOLOGY_TEST_OPA_URL"), os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
	if validateBackupOPA(opa) != nil || python == "" {
		t.Fatal("topology transfer requires a loopback OPA and ONTOLOGY_TEST_IMPORT_PYTHON with RDFLib")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	stores := openGraphStores(t, ctx, dsns)
	source := startGraphSite(t, ctx, stores[0], stores[1], opa)
	target := startGraphSite(t, ctx, stores[2], stores[3], opa)
	if source.tenant == target.tenant || source.origin == target.origin || source.admin.cookies[0].Value == target.admin.cookies[0].Value {
		t.Fatal("expected independent sites and sessions")
	}
	var session c.Session
	target.admin.request("GET", target.meta.URL+"/metadata/auth/session", nil, nil, 200, &session)
	src, nodes, original := seedTopologyGraph(t, source)
	dir := t.TempDir()
	run := func(site graphSite, module string, args ...string) string {
		t.Helper()
		out, err := runPythonCLI(ctx, python, module, site.certificate, site.password, args...)
		if err != nil {
			t.Fatalf("%s failed during topology transfer (output redacted)", module)
		}
		return out
	}
	reject := func(module, reason string, args []string) {
		t.Helper()
		out, err := runPythonCLI(ctx, python, module, target.certificate, target.password, args...)
		if err == nil || !strings.Contains(out, reason) || strings.Contains(out, "Traceback") {
			t.Fatalf("%s: expected rejection containing %q", module, reason)
		}
	}
	export := func(site graphSite, m topologyModel, module, path string, extra ...string) string {
		t.Helper()
		args := []string{"--url", site.origin, "--tenant", site.tenant, "--username", "admin", "--category", m.category, "--iri-base", topologyBase, "--output", path}
		run(site, module, append(args, extra...)...)
		content, err := os.ReadFile(path)
		if err != nil || len(content) == 0 {
			t.Fatal("missing topology graph export")
		}
		return string(content)
	}
	const (
		exportDefs  = "tools.ontology_export"
		exportFacts = "tools.ontology_facts"
		importDefs  = "tools.ontology_import"
		loadFacts   = "tools.ontology_load_facts"
	)
	defs, facts, receipt := filepath.Join(dir, "definitions.nt"), filepath.Join(dir, "facts.nt"), filepath.Join(dir, "import.jsonl")
	defText := export(source, src, exportDefs, defs)
	factText := export(source, src, exportFacts, facts, src.selection()...)
	checkTopologyRDF(t, src, original, defText, factText)
	args := []string{defs, "--url", target.origin, "--tenant", target.tenant, "--username", "admin", "--category-name", "拓扑交换目标", "--group-name", "导入拓扑"}
	for _, r := range topologyRelations {
		args = append(args, "--managed-link", src.links[r.name])
	}
	reject(importDefs, "--managed-link", args[:len(args)-2])
	var plan struct{ SHA256 string }
	var result topologyImportResult
	if json.Unmarshal([]byte(run(target, importDefs, args...)), &plan) != nil || len(plan.SHA256) != 64 ||
		json.Unmarshal([]byte(run(target, importDefs, append(args, "--apply", plan.SHA256, "--receipt", receipt)...)), &result) != nil ||
		result.CategoryID == "" || result.CategoryID == src.category || result.GroupID == "" || len(result.IDs) != 1+len(src.links) {
		t.Fatal("invalid topology definition preview or import")
	}

	type report struct {
		ontologyGraphReport
		TreeEdges, DagEdges int
	}
	load := func(path string, model topologyModel, extra ...string) []string {
		args := []string{path, "--url", target.origin, "--tenant", target.tenant, "--username", "admin", "--category", result.CategoryID,
			"--iri-base", topologyBase, "--batch", c.NewID()}
		return append(append(args, model.selection()...), extra...)
	}
	check := func(args []string) report {
		t.Helper()
		var out report
		if json.Unmarshal([]byte(run(target, loadFacts, args...)), &out) != nil || len(out.Plan) != 64 ||
			out.Batch != args[slices.Index(args, "--batch")+1] || out.Objects != 4 || out.Links != 15 || out.TreeEdges != 5 || out.DagEdges != 10 ||
			out.PropertyEdges != 0 || out.PropertyValues != 0 || out.Intervals != 0 || out.Unbounded != 0 ||
			out.Committed != slices.Contains(args, "--apply") || (out.Replayed != nil) != out.Committed {
			t.Fatal("invalid topology fact report or edge classification")
		}
		return out
	}
	mapped := load(facts, src, "--definitions", defs, "--definition-receipt", receipt, "--user-id", session.User.ID)
	preview := check(mapped)
	dst := checkTopologyMapping(t, target, session.User.ID, src, result, preview.ontologyGraphReport)

	// Reject during preview, before any --apply digest can mask a bad graph.
	t.Log("checking explicit Link selection, definition receipt and topology constraints")
	unselected := slices.Index(mapped, "--link")
	reject(loadFacts, "选择不符", slices.Delete(slices.Clone(mapped), unselected, unselected+2))
	tamper := func(name, text, old, replacement string) string {
		t.Helper()
		path := filepath.Join(dir, name+".nt")
		changed := strings.Replace(text, old, replacement, 1)
		if changed == text || os.WriteFile(path, []byte(changed), 0600) != nil {
			t.Fatalf("could not build %s fixture", name)
		}
		return path
	}
	badDefinition := slices.Clone(mapped)
	badDefinition[slices.Index(mapped, "--definitions")+1] = tamper("changed-definition", defText,
		"vocab/topology> \"tree\" .", "vocab/topology> \"dag\" .")
	reject(loadFacts, "发布计划不符", badDefinition)
	badFact := func(name, old, replacement, reason string) {
		t.Helper()
		bad := slices.Clone(mapped)
		bad[0] = tamper(name, factText, old, replacement)
		reject(loadFacts, reason, bad)
	}
	badFact("changed-topology", "vocab/topology> \"tree\""+topologyString, "vocab/topology> \"dag\""+topologyString, "拓扑或基数")
	badFact("changed-cardinality", "vocab/topologyCardinality> \"1:1\""+topologyString, "vocab/topologyCardinality> \"1:N\""+topologyString, "拓扑或基数")
	badFact("property-marker", "vocab/topologyCardinality>", "vocab/propertyCardinality>", "关系声明不完整")
	badFact("temporal-marker", "vocab/topology>", "vocab/validFrom>", "关系声明不完整")
	chain := original.edges[topologyArc{src.links["反向链"], nodes["乙"], nodes["甲"]}]
	branch := original.edges[topologyArc{src.links["分支树"], nodes["乙"], nodes["丁"]}]
	badFact("cycle", topologyObject(src, chain, nodes["甲"]), topologyObject(src, chain, nodes["丙"]), "有向环")
	badFact("two-parents", topologyObject(src, branch, nodes["丁"]), topologyObject(src, branch, nodes["丙"]), "基数")
	empty := readTopologyState(t, target, dst)
	if len(empty.rows) != 0 {
		t.Fatal("preview or rejected input created target nodes")
	}

	apply := func(args []string, plan report, before topologyState) topologyState {
		t.Helper()
		args = append(slices.Clone(args), "--apply", plan.Plan)
		commit := func(replay bool) topologyState {
			t.Helper()
			out := check(args)
			if out.Plan != plan.Plan || out.Replayed == nil || *out.Replayed != replay ||
				!reflect.DeepEqual(out.Mapping, plan.Mapping) || !reflect.DeepEqual(out.ETags, plan.ETags) {
				t.Fatal("commit or replay differs from confirmed topology plan")
			}
			return readTopologyState(t, target, dst)
		}
		initial := commit(false)
		fresh := checkTopologyCopy(t, dst, original, before, initial)
		// Both direct writes must fail and leave the committed graph intact.
		for _, invalid := range []struct{ link, from, to string }{
			{"菱形图", "丁", "甲"}, {"分支树", "丙", "丁"},
		} {
			var problem c.Error
			target.admin.request("POST", target.data.URL+"/data/links/"+dst.links[invalid.link]+"/instances",
				c.LinkWriteRequest{SourceID: fresh[invalid.from], TargetID: fresh[invalid.to]}, nil, 409, &problem)
			if problem.Code != "link_topology_conflict" {
				t.Fatalf("%s: expected topology conflict", invalid.link)
			}
		}
		if !reflect.DeepEqual(commit(true), initial) {
			t.Fatal("rejected writes or replay changed nodes, edges or ETags")
		}
		return initial
	}
	t.Log("applying and replaying the mapped graph on the independent target")
	first := apply(mapped, preview, empty)
	t.Log("exporting and copying the graph within the same target model")
	localFacts := filepath.Join(dir, "local.nt")
	export(target, dst, exportFacts, localFacts, dst.selection()...)
	local := load(localFacts, dst)
	localPreview := check(local)
	if !reflect.DeepEqual(readTopologyState(t, target, dst), first) {
		t.Fatal("same-model preview changed the mapped graph")
	}
	apply(local, localPreview, first)
	if !reflect.DeepEqual(readTopologyState(t, source, src), original) ||
		export(source, src, exportDefs, defs+".after") != defText ||
		export(source, src, exportFacts, facts+".after", src.selection()...) != factText {
		t.Fatal("topology transfer changed source identities, ETags, definitions or facts")
	}
}
