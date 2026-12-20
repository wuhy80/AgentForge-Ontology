package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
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

const (
	orderedBase = "https://example.test/ordered/"
	ordinalType = "^^<http://www.w3.org/2001/XMLSchema#long>"
)

var orderedCards = map[string]string{"共享成员": "N:M", "独立成员": "1:N"}

func orderedDefinition(schema, name string) *c.Link {
	return &c.Link{SourceSchemaID: schema, TargetSchemaID: schema, ForwardName: name + "列表", ReverseName: name + "来源",
		Ordered: true, Cardinality: orderedCards[name], OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}
}

type memberScope struct{ link, source string }

func readMemberOrder(t *testing.T, site graphSite, scope memberScope, limit int) c.LinkOrderPage {
	t.Helper()
	path := site.data.URL + "/data/links/" + scope.link + "/order?sourceId=" + scope.source + "&direction=asc&limit=" + strconv.Itoa(limit)
	var all c.LinkOrderPage
	for cursor := ""; ; {
		var page c.LinkOrderPage
		headers := site.admin.request("GET", path+cursor, nil, nil, 200, &page)
		if !page.Complete || len(page.ReadableFields) != 0 || page.ETag == "" || headers.Get("ETag") != strconv.Quote(page.ETag) ||
			all.ETag != "" && all.ETag != page.ETag || page.HasMore != (page.NextCursor != "") ||
			len(page.Data) > limit || page.HasMore && len(page.Data) != limit || len(all.Data)+len(page.Data) > c.MaxOrderedLinkMembers {
			t.Fatal("incomplete or unstable ordered scope")
		}
		all.ETag, all.Complete = page.ETag, true
		all.Data = append(all.Data, page.Data...)
		if !page.HasMore {
			break
		}
		cursor = "&cursor=" + url.QueryEscape(page.NextCursor)
	}
	for i, item := range all.Data {
		var prev, next string
		if i > 0 {
			prev = all.Data[i-1].ID
		}
		if i+1 < len(all.Data) {
			next = all.Data[i+1].ID
		}
		if item.ID == "" || item.LinkID != scope.link || item.SourceID != scope.source || item.PreviousEdgeID != prev || item.NextEdgeID != next {
			t.Fatal("broken ordered membership or adjacency across pages")
		}
	}
	return all
}

// Reuse the single-schema graph reader for independent inbound and outbound
// checks. The order endpoint additionally exposes scope ETags and neighbors.
type orderedGraph struct {
	topologyState
	scopes map[memberScope]c.LinkOrderPage
}

func readOrderedGraph(t *testing.T, site graphSite, m topologyModel) orderedGraph {
	t.Helper()
	g := orderedGraph{readTopologyState(t, site, m), map[memberScope]c.LinkOrderPage{}}
	for arc := range g.edges {
		scope := memberScope{arc.link, arc.from}
		if _, ok := g.scopes[scope]; ok {
			continue
		}
		page := readMemberOrder(t, site, scope, 2)
		for _, item := range page.Data {
			if !reflect.DeepEqual(item.LinkInstance, g.edges[topologyArc{scope.link, scope.source, item.TargetID}]) {
				t.Fatal("order and bidirectional instance reads disagree")
			}
		}
		g.scopes[scope] = page
	}
	return g
}

func seedOrderedGraph(t *testing.T, site graphSite) (topologyModel, map[memberScope][]string) {
	t.Helper()
	var cat, group c.Organization
	site.admin.request("POST", site.meta.URL+"/metadata/categories", map[string]string{"name": "有序交换源"}, nil, 201, &cat)
	site.admin.request("POST", site.meta.URL+"/metadata/groups", map[string]string{"name": "成员分组", "categoryId": cat.ID}, nil, 201, &group)
	publish := func(d c.Definition) string {
		t.Helper()
		d.CategoryID, d.GroupID = cat.ID, group.ID
		var draft c.CurrentDefinition
		path := site.meta.URL + "/metadata/definitions"
		h := site.admin.request("POST", path, d, nil, 201, &draft)
		site.admin.request("POST", path+"/"+draft.Definition.ID+"/publish", nil, map[string]string{"If-Match": h.Get("ETag")}, 200, nil)
		return draft.Definition.ID
	}
	m := topologyModel{category: cat.ID, field: c.NewID(), links: map[string]string{}}
	m.schema = publish(c.Definition{Kind: c.KindSchema, Name: "成员节点", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
		Properties: []c.Property{{ID: m.field, Name: "名称", DataType: "string", Required: true}}}})
	ids := map[string]string{}
	targets := []string{"甲", "乙", "丙"}
	for _, label := range append(targets, "列表一", "列表二") {
		var row c.Instance
		site.admin.request("POST", site.data.URL+"/data/schemas/"+m.schema+"/instances", c.WriteRequest{
			IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{m.field: raw(label)}}, nil, 201, &row)
		ids[label] = row.ID
	}
	slices.SortFunc(targets, func(a, b string) int { return strings.Compare(ids[a], ids[b]) })
	want := map[memberScope][]string{}
	used := map[[3]int]bool{}
	for _, key := range []memberScope{{"共享成员", "列表一"}, {"共享成员", "列表二"}, {"独立成员", "列表一"}} {
		if m.links[key.link] == "" {
			m.links[key.link] = publish(c.Definition{Kind: c.KindLink, Name: key.link, Link: orderedDefinition(m.schema, key.link)})
		}
		scope := memberScope{m.links[key.link], ids[key.source]}
		path := site.data.URL + "/data/links/" + scope.link
		for _, label := range targets {
			site.admin.request("POST", path+"/instances", c.LinkWriteRequest{SourceID: scope.source, TargetID: ids[label]}, nil, 201, nil)
		}
		page := readMemberOrder(t, site, scope, 100)
		if len(page.Data) != len(targets) {
			t.Fatal("missing appended members")
		}
		for i, label := range targets {
			if page.Data[i].TargetID != ids[label] {
				t.Fatal("source append did not preserve insertion order")
			}
		}
		// Move one member out of target UUID order. Four possible moves
		// leave a distinct order per scope even after excluding edge UUID order.
		for _, move := range []struct {
			order        [3]int
			edge, before int
		}{
			{[3]int{1, 0, 2}, 1, 0}, {[3]int{2, 0, 1}, 2, 0},
			{[3]int{0, 2, 1}, 2, 1}, {[3]int{1, 2, 0}, 0, -1},
		} {
			p := move.order
			a, b, d := page.Data[p[0]].ID, page.Data[p[1]].ID, page.Data[p[2]].ID
			if used[p] || a < b && b < d {
				continue
			}
			change := c.LinkOrderChange{SourceID: scope.source, EdgeID: page.Data[move.edge].ID}
			if move.before >= 0 {
				change.BeforeID = page.Data[move.before].ID
			}
			site.admin.request("PUT", path+"/order", change, map[string]string{"If-Match": strconv.Quote(page.ETag)}, 200, nil)
			want[key] = []string{targets[p[0]], targets[p[1]], targets[p[2]]}
			used[p] = true
			break
		}
	}
	return m, want
}

func checkOrderedCopy(t *testing.T, m topologyModel, want map[memberScope][]string, source, before, after orderedGraph) {
	t.Helper()
	if len(want) != 3 || len(after.rows) != len(before.rows)+5 || len(after.edges) != len(before.edges)+9 || len(after.scopes) != len(before.scopes)+len(want) {
		t.Fatal("expected one new graph of five objects and three independent ordered lists")
	}
	for key, page := range before.scopes {
		if !reflect.DeepEqual(after.scopes[key], page) {
			t.Fatal("copy changed an existing list or scope ETag")
		}
	}
	nodes := map[string]string{}
	for id, row := range after.rows {
		if old, ok := before.rows[id]; ok {
			if !reflect.DeepEqual(old, row) {
				t.Fatal("existing member changed")
			}
			continue
		}
		var label string
		if source.rows[id].ID != "" || json.Unmarshal(row.Values[m.field], &label) != nil || nodes[label] != "" {
			t.Fatal("member identity reused or label duplicated")
		}
		nodes[label] = id
	}
	used := map[string]bool{}
	for _, edge := range source.edges {
		used[edge.ID] = true
	}
	for key, labels := range want {
		page := after.scopes[memberScope{m.links[key.link], nodes[key.source]}]
		if len(page.Data) != len(labels) {
			t.Fatalf("%s: missing ordered list", key.link)
		}
		for i, label := range labels {
			item := page.Data[i]
			if used[item.ID] || item.TargetID != nodes[label] {
				t.Fatalf("%s/%s: member %d lost its position or fresh identity", key.link, key.source, i+1)
			}
		}
	}
}

func checkOrderedRDF(t *testing.T, m topologyModel, g orderedGraph, defs, facts string) {
	t.Helper()
	var lines []string
	node := func(id string) string { return "<" + orderedBase + "instance/" + m.schema + "/" + id + ">" }
	for id, row := range g.rows {
		lines = append(lines, node(id)+" <"+topologyRDF+"type> <"+orderedBase+"schema/"+m.schema+"> .",
			node(id)+" <"+orderedBase+"field/"+m.schema+"/"+m.field+"> "+string(row.Values[m.field])+topologyString+" .")
	}
	for name, id := range m.links {
		link := "<" + orderedBase + "link/" + id + ">"
		flag := " <" + orderedBase + "vocab/ordered> \"true\""
		card := " <" + orderedBase + "vocab/orderedCardinality> " + strconv.Quote(orderedCards[name])
		if strings.Count(defs, link+flag+" .\n") != 1 || strings.Count(defs, link+card+" .\n") != 1 {
			t.Fatalf("%s: missing plain ordered annotations", name)
		}
		for scope, page := range g.scopes {
			if scope.link != id {
				continue
			}
			for i, item := range page.Data {
				s := "<" + orderedBase + "edge/" + id + "/" + item.ID + ">"
				lines = append(lines, s+" <"+topologyRDF+"type> <"+topologyRDF+"Statement> .",
					s+" <"+topologyRDF+"subject> "+node(scope.source)+" .", s+" <"+topologyRDF+"predicate> "+link+" .",
					s+" <"+topologyRDF+"object> "+node(item.TargetID)+" .", s+flag+topologyString+" .", s+card+topologyString+" .",
					s+" <"+orderedBase+"vocab/ordinal> "+strconv.Quote(strconv.Itoa(i+1))+ordinalType+" .")
			}
		}
	}
	slices.Sort(lines)
	if facts != strings.Join(lines, "\n")+"\n" {
		t.Fatal("expected exactly seven triples per member with scope-local ordinals")
	}
}

func openIndependentGraphSites(t *testing.T, ctx context.Context) (graphSite, graphSite, string) {
	t.Helper()
	dsns := [4]string{os.Getenv("ONTOLOGY_TEST_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_DSN"),
		os.Getenv("ONTOLOGY_TEST_TARGET_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_TARGET_DATA_DSN")}
	if dsns[2] == "" && dsns[3] == "" {
		t.Skip("set both ONTOLOGY_TEST_TARGET_*_DSN variables for independent graph transfer")
	}
	opa, python := os.Getenv("ONTOLOGY_TEST_OPA_URL"), os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
	if validateBackupOPA(opa) != nil || python == "" {
		t.Fatal("graph transfer requires loopback OPA and ONTOLOGY_TEST_IMPORT_PYTHON with RDFLib")
	}
	stores := openGraphStores(t, ctx, dsns)
	source := startGraphSite(t, ctx, stores[0], stores[1], opa)
	target := startGraphSite(t, ctx, stores[2], stores[3], opa)
	if source.tenant == target.tenant || source.origin == target.origin || source.admin.cookies[0].Value == target.admin.cookies[0].Value {
		t.Fatal("expected independent graph sites and sessions")
	}
	return source, target, python
}

func checkOrderedMapping(t *testing.T, target graphSite, userID string, src topologyModel, result topologyImportResult, preview ontologyGraphReport) topologyModel {
	t.Helper()
	if preview.URL != target.origin || preview.Tenant != target.tenant || preview.UserID != userID ||
		preview.CategoryID != result.CategoryID || len(preview.Mapping) != 4 || len(preview.ETags) != 3 {
		t.Fatal("ordered mapping did not pin the target site and definitions")
	}
	current := func(kind, old string) c.Definition {
		t.Helper()
		iri := orderedBase + kind + "/" + old
		id := result.IDs[iri]
		if id == "" || id == old || preview.Mapping[iri] != id {
			t.Fatal("invalid ordered definition identity")
		}
		var rec c.CurrentDefinition
		target.admin.request("GET", target.meta.URL+"/metadata/definitions/"+id, nil, nil, 200, &rec)
		d := rec.Definition
		if rec.Status != "active" || rec.ETag == "" || rec.ETag != preview.ETags[id] || d.ID != id ||
			d.TenantID != target.tenant || d.CategoryID != result.CategoryID || d.GroupID != result.GroupID {
			t.Fatal("ordered definition differs from publication")
		}
		return d
	}
	schema := current("schema", src.schema)
	field := preview.Mapping[orderedBase+"field/"+src.schema+"/"+src.field]
	if field == "" || field == src.field || schema.Schema == nil || len(schema.Schema.Properties) != 1 || schema.Schema.Properties[0].ID != field {
		t.Fatal("ordered member field not remapped")
	}
	dst := topologyModel{category: result.CategoryID, schema: schema.ID, field: field, links: map[string]string{}}
	for name, old := range src.links {
		d := current("link", old)
		if d.Name != name || !reflect.DeepEqual(d.Link, orderedDefinition(dst.schema, name)) {
			t.Fatalf("%s: ordered declaration changed", name)
		}
		dst.links[name] = d.ID
	}
	return dst
}

// Run separately against four fresh security_graph_ stores.
func TestOntologyOrderedGraphTransfer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	source, target, python := openIndependentGraphSites(t, ctx)
	var session c.Session
	target.admin.request("GET", target.meta.URL+"/metadata/auth/session", nil, nil, 200, &session)
	src, want := seedOrderedGraph(t, source)
	original := readOrderedGraph(t, source, src)
	checkOrderedCopy(t, src, want, orderedGraph{}, orderedGraph{}, original)

	dir := t.TempDir()
	run := func(site graphSite, module string, args []string) string {
		t.Helper()
		out, err := runPythonCLI(ctx, python, module, site.certificate, site.password, args...)
		if err != nil {
			t.Fatalf("%s failed during ordered transfer (output redacted)", module)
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
	selectLinks := func(m topologyModel, flag string) []string {
		return []string{flag, m.links["共享成员"], flag, m.links["独立成员"]}
	}
	selection := func(m topologyModel) []string {
		return append([]string{"--select", m.schema, m.field}, selectLinks(m, "--link")...)
	}
	export := func(site graphSite, m topologyModel, prefix string, g orderedGraph) (string, string) {
		t.Helper()
		read := func(module, name string, extra ...string) string {
			t.Helper()
			path := filepath.Join(dir, prefix+name+".nt")
			args := []string{"--url", site.origin, "--tenant", site.tenant, "--username", "admin", "--category", m.category,
				"--iri-base", orderedBase, "--output", path}
			run(site, module, append(args, extra...))
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal("missing ordered export")
			}
			return string(data)
		}
		defs := read("tools.ontology_export", "definitions")
		facts := read("tools.ontology_facts", "facts", selection(m)...)
		checkOrderedRDF(t, m, g, defs, facts)
		return defs, facts
	}
	const importDefs, loadFacts = "tools.ontology_import", "tools.ontology_load_facts"
	defText, factText := export(source, src, "", original)
	defs, receipt := filepath.Join(dir, "definitions.nt"), filepath.Join(dir, "receipt.jsonl")
	args := []string{defs, "--url", target.origin, "--tenant", target.tenant, "--username", "admin", "--category-name", "有序交换目标", "--group-name", "导入成员"}
	args = append(args, selectLinks(src, "--managed-link")...)
	reject("implicit managed storage", importDefs, args[:len(args)-2])
	var plan struct{ SHA256 string }
	var result topologyImportResult
	if json.Unmarshal([]byte(run(target, importDefs, args)), &plan) != nil || len(plan.SHA256) != 64 ||
		json.Unmarshal([]byte(run(target, importDefs, append(args, "--apply", plan.SHA256, "--receipt", receipt))), &result) != nil ||
		result.CategoryID == "" || result.CategoryID == src.category || result.GroupID == "" || len(result.IDs) != 3 {
		t.Fatal("invalid ordered definition plan or publication")
	}

	type report struct {
		ontologyGraphReport
		OrderedEdges, CompositionEdges, TreeEdges, DagEdges int
	}
	load := func(args []string) report {
		t.Helper()
		var out report
		if json.Unmarshal([]byte(run(target, loadFacts, args)), &out) != nil || len(out.Plan) != 64 ||
			out.Batch != args[slices.Index(args, "--batch")+1] || out.Objects != len(original.rows) || out.Links != len(original.edges) ||
			out.OrderedEdges != out.Links || out.CompositionEdges != 0 || out.TreeEdges != 0 || out.DagEdges != 0 ||
			out.PropertyEdges != 0 || out.PropertyValues != 0 || out.Intervals != 0 || out.Unbounded != 0 ||
			out.Committed != slices.Contains(args, "--apply") || (out.Replayed != nil) != out.Committed {
			t.Fatal("invalid ordered transfer report")
		}
		return out
	}
	loadArgs := func(m topologyModel, file string) []string {
		return append([]string{filepath.Join(dir, file), "--url", target.origin, "--tenant", target.tenant, "--username", "admin",
			"--category", result.CategoryID, "--iri-base", orderedBase, "--batch", c.NewID()}, selection(m)...)
	}
	mapped := append(loadArgs(src, "facts.nt"), "--definitions", defs, "--definition-receipt", receipt, "--user-id", session.User.ID)
	preview := load(mapped)
	dst := checkOrderedMapping(t, target, session.User.ID, src, result, preview.ontologyGraphReport)

	modified := func(name, changed string) []string {
		t.Helper()
		bad := slices.Clone(mapped)
		bad[0] = filepath.Join(dir, name+".nt")
		if changed == factText || os.WriteFile(bad[0], []byte(changed), 0600) != nil {
			t.Fatalf("invalid %s fixture", name)
		}
		return bad
	}
	// Reject malformed ordinals during preview, independently of --apply.
	for _, tc := range []struct{ name, old, replacement string }{
		{"gap", "ordinal> \"2\"" + ordinalType, "ordinal> \"4\"" + ordinalType},
		{"duplicate", "ordinal> \"2\"" + ordinalType, "ordinal> \"1\"" + ordinalType},
		{"zero", "ordinal> \"1\"" + ordinalType, "ordinal> \"0\"" + ordinalType},
		{"datatype", "ordinal> \"1\"" + ordinalType, "ordinal> \"1\"" + topologyString},
		{"flag", "ordered> \"true\"", "ordered> \"false\""},
		{"cardinality", "orderedCardinality> \"1:N\"", "orderedCardinality> \"N:M\""},
	} {
		reject(tc.name, loadFacts, modified(tc.name, strings.Replace(factText, tc.old, tc.replacement, 1)))
	}
	// Swapping positions within every scope is valid but needs a new confirmation.
	one, two := "ordinal> \"1\""+ordinalType, "ordinal> \"2\""+ordinalType
	swapped := modified("swapped", strings.NewReplacer(one, two, two, one).Replace(factText))
	if load(swapped).Plan == preview.Plan {
		t.Fatal("reordering did not change the preview digest")
	}
	reject("changed order after preview", loadFacts, append(swapped, "--apply", preview.Plan))

	apply := func(args []string, plan report, before orderedGraph) orderedGraph {
		t.Helper()
		if len(before.rows) != 0 && !reflect.DeepEqual(readOrderedGraph(t, target, dst), before) {
			t.Fatal("ordered preview changed target data")
		}
		args = append(slices.Clone(args), "--apply", plan.Plan)
		commit := func(replay bool) orderedGraph {
			t.Helper()
			out := load(args)
			if out.Plan != plan.Plan || out.Replayed == nil || *out.Replayed != replay ||
				!reflect.DeepEqual(out.Mapping, plan.Mapping) || !reflect.DeepEqual(out.ETags, plan.ETags) {
				t.Fatal("ordered commit or replay differs from confirmed plan")
			}
			return readOrderedGraph(t, target, dst)
		}
		first := commit(false)
		checkOrderedCopy(t, dst, want, original, before, first)
		if !reflect.DeepEqual(commit(true), first) {
			t.Fatal("replay changed members, neighbors or ETags")
		}
		return first
	}
	empty := readOrderedGraph(t, target, dst)
	if len(empty.rows) != 0 {
		t.Fatal("ordered preview created objects")
	}
	first := apply(mapped, preview, empty)
	export(target, dst, "local-", first)
	local := loadArgs(dst, "local-facts.nt")
	apply(local, load(local), first)
	afterDefs, afterFacts := export(source, src, "after-", original)
	if afterDefs != defText || afterFacts != factText || !reflect.DeepEqual(readOrderedGraph(t, source, src), original) {
		t.Fatal("transfer changed source definitions, facts, order or ETags")
	}
}
