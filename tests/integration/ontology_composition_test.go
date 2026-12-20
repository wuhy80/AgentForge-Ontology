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

const (
	compositionBase = "https://example.test/composition/"
	wholeModel      = "总成"
	partModel       = "零件"
)

var compositionObjects = []struct{ key, model, label string }{
	{"a", wholeModel, "总成甲"}, {"b", wholeModel, "总成乙"}, {"c", wholeModel, "独立总成"},
	{"x", partModel, "零件一"}, {"y", partModel, "零件二"}, {"z", partModel, "零件三"},
}

type compositionRelation struct {
	name, target, cardinality string
	required, cascade         bool
	pairs                     [][2]string
}

// The requirement applies to all parts. A part owned through a different
// composition Link also satisfies it. The isolated whole needs no owner.
var compositionRelations = []compositionRelation{
	{"常规零件", partModel, "1:N", true, false, [][2]string{{"a", "x"}, {"a", "y"}}},
	{"专用零件", partModel, "1:1", false, true, [][2]string{{"b", "z"}}},
	{"下级总成", wholeModel, "1:1", false, false, [][2]string{{"a", "b"}}},
}

type compositionModel struct {
	category string
	ids      map[string]string // definition name -> ID
	fields   map[string]string // schema ID -> field ID
}

func (r compositionRelation) definition(m compositionModel) *c.Link {
	return &c.Link{SourceSchemaID: m.ids[wholeModel], TargetSchemaID: m.ids[r.target],
		ForwardName: "包含" + r.name, ReverseName: "所属" + r.name, Composition: true,
		Cardinality: r.cardinality, RequiredOwner: r.required, CascadeDeleteParts: r.cascade,
		OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}
}

func (m compositionModel) selection() []string {
	var args []string
	for _, name := range []string{wholeModel, partModel} {
		id := m.ids[name]
		args = append(args, "--select", id, m.fields[id])
	}
	for _, r := range compositionRelations {
		args = append(args, "--link", m.ids[r.name])
	}
	return args
}

func seedCompositionGraph(t *testing.T, site graphSite) compositionModel {
	t.Helper()
	var cat, group c.Organization
	site.admin.request("POST", site.meta.URL+"/metadata/categories", map[string]string{"name": "组合交换源"}, nil, 201, &cat)
	site.admin.request("POST", site.meta.URL+"/metadata/groups", map[string]string{"name": "组合分组", "categoryId": cat.ID}, nil, 201, &group)
	m := compositionModel{cat.ID, map[string]string{}, map[string]string{}}
	publish := func(d c.Definition) {
		t.Helper()
		d.CategoryID, d.GroupID = cat.ID, group.ID
		var draft c.CurrentDefinition
		path := site.meta.URL + "/metadata/definitions"
		headers := site.admin.request("POST", path, d, nil, 201, &draft)
		m.ids[d.Name] = draft.Definition.ID
		site.admin.request("POST", path+"/"+draft.Definition.ID+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	}
	for _, name := range []string{wholeModel, partModel} {
		field := c.NewID()
		publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{{ID: field, Name: "名称", DataType: "string", Required: true}}}})
		m.fields[m.ids[name]] = field
	}
	tx := c.WriteTransactionRequest{IdempotencyKey: c.NewID()}
	for _, obj := range compositionObjects {
		schema := m.ids[obj.model]
		tx.Operations = append(tx.Operations, c.TransactionOperation{SchemaID: schema, Operation: "create", ClientKey: obj.key,
			Values: map[string]json.RawMessage{m.fields[schema]: raw(obj.label)}})
	}
	for _, r := range compositionRelations {
		publish(c.Definition{Kind: c.KindLink, Name: r.name, Link: r.definition(m)})
		for _, pair := range r.pairs {
			tx.Links = append(tx.Links, c.TransactionLinkCreate{LinkID: m.ids[r.name], ClientKey: "owns-" + pair[1],
				Source: c.TransactionEndpoint{ClientKey: pair[0]}, Target: c.TransactionEndpoint{ClientKey: pair[1]}})
		}
	}
	var result c.WriteTransactionResult
	site.admin.request("POST", site.data.URL+"/data/transactions", tx, nil, 200, &result)
	if !result.Atomic || !result.Committed || result.Replayed || result.Error != nil ||
		len(result.Results) != len(tx.Operations) || len(result.LinkResults) != len(tx.Links) {
		t.Fatal("source composition transaction did not commit all objects and owners")
	}
	return m
}

type compositionState struct {
	rows  map[string]c.Instance
	edges map[string]c.LinkInstance
}

func readCompositionState(t *testing.T, site graphSite, m compositionModel) compositionState {
	t.Helper()
	state := compositionState{rows: map[string]c.Instance{}}
	for schema, field := range m.fields {
		var page c.QueryResult
		site.admin.request("POST", site.data.URL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: schema},
			Select: []string{field}, Page: c.Page{Limit: 10}}, nil, 200, &page)
		if page.HasMore || page.NextCursor != "" {
			t.Fatal("truncated composition objects")
		}
		for _, row := range page.Data {
			if row.ID == "" || state.rows[row.ID].ID != "" || row.SchemaID != schema || row.ETag == "" ||
				len(row.Values) != 1 || row.Values[field] == nil {
				t.Fatal("duplicate or invalid composition object")
			}
			state.rows[row.ID] = row
		}
	}
	for _, direction := range []string{"out", "in"} {
		edges := map[string]c.LinkInstance{}
		for _, r := range compositionRelations {
			link := m.ids[r.name]
			src, dst := m.ids[wholeModel], m.ids[r.target]
			for anchor, row := range state.rows {
				if direction == "out" && row.SchemaID != src || direction == "in" && row.SchemaID != dst {
					continue
				}
				var page struct {
					Data             []c.LinkInstance
					AsOf, NextCursor string
					HasMore          bool
					ReadableFields   []string
				}
				site.admin.request("GET", site.data.URL+"/data/links/"+link+"/instances?limit=10&direction="+direction+"&instanceId="+anchor, nil, nil, 200, &page)
				if page.HasMore || page.NextCursor != "" || page.AsOf != "" || len(page.ReadableFields) != 0 {
					t.Fatalf("%s: unexpected composition page metadata", r.name)
				}
				for _, edge := range page.Data {
					if edge.ID == "" || edges[edge.ID].ID != "" || edge.LinkID != link || edge.ETag == "" ||
						edge.ContextID != "" || edge.ValidFrom != "" || edge.ValidTo != "" || len(edge.Values) != 0 ||
						state.rows[edge.SourceID].SchemaID != src || state.rows[edge.TargetID].SchemaID != dst ||
						direction == "out" && edge.SourceID != anchor || direction == "in" && edge.TargetID != anchor {
						t.Fatalf("%s: duplicate or invalid %s edge", r.name, direction)
					}
					edges[edge.ID] = edge
				}
			}
		}
		if direction == "in" && !reflect.DeepEqual(state.edges, edges) {
			t.Fatal("ownership differs between outgoing and incoming reads")
		}
		state.edges = edges
	}
	return state
}

// Check just the newly created component against the fixture, preserving
// every previous identity, value, endpoint and ETag on a same-model copy.
func checkCompositionCopy(t *testing.T, m compositionModel, source, before, after compositionState) map[string]string {
	t.Helper()
	for id, row := range before.rows {
		if !reflect.DeepEqual(after.rows[id], row) {
			t.Fatal("copy changed an existing object")
		}
	}
	for id, edge := range before.edges {
		if !reflect.DeepEqual(after.edges[id], edge) {
			t.Fatal("copy changed an existing ownership edge")
		}
	}
	nodes := map[string]string{}
	for id, row := range after.rows {
		if before.rows[id].ID != "" {
			continue
		}
		if source.rows[id].ID != "" {
			t.Fatal("source object ID reused")
		}
		for _, obj := range compositionObjects {
			if row.SchemaID == m.ids[obj.model] && string(row.Values[m.fields[row.SchemaID]]) == string(raw(obj.label)) {
				nodes[obj.key] = id
			}
		}
	}
	if len(nodes) != len(compositionObjects) || len(after.rows) != len(before.rows)+len(nodes) {
		t.Fatal("expected one new copy with exact object values")
	}
	expected := map[[3]string]bool{}
	for _, r := range compositionRelations {
		for _, pair := range r.pairs {
			expected[[3]string{m.ids[r.name], nodes[pair[0]], nodes[pair[1]]}] = true
		}
	}
	for id, edge := range after.edges {
		if before.edges[id].ID != "" {
			continue
		}
		key := [3]string{edge.LinkID, edge.SourceID, edge.TargetID}
		if source.edges[id].ID != "" || !expected[key] {
			t.Fatal("reused, duplicate or misdirected ownership edge")
		}
		delete(expected, key)
	}
	if len(expected) != 0 {
		t.Fatal("missing ownership between fresh objects")
	}
	return nodes
}

const (
	compositionRDF    = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	compositionString = "^^<http://www.w3.org/2001/XMLSchema#string>"
)

func (r compositionRelation) annotations() map[string]string {
	return map[string]string{"composition": "true", "compositionCardinality": r.cardinality,
		"requiredOwner": strconv.FormatBool(r.required), "cascadeDeleteParts": strconv.FormatBool(r.cascade)}
}

func checkCompositionDefinitions(t *testing.T, m compositionModel, text string) {
	t.Helper()
	for _, r := range compositionRelations {
		for term, value := range r.annotations() {
			predicate := "<" + compositionBase + "vocab/" + term + ">"
			declaration := predicate + " <" + compositionRDF + "type> <http://www.w3.org/2002/07/owl#AnnotationProperty> .\n"
			prefix := "<" + compositionBase + "link/" + m.ids[r.name] + "> " + predicate + " "
			if strings.Count(text, declaration) != 1 || strings.Count(text, prefix) != 1 ||
				!strings.Contains(text, prefix+strconv.Quote(value)+" .\n") {
				t.Fatalf("%s: missing or ambiguous plain annotation %s", r.name, term)
			}
		}
	}
}

func compositionFacts(m compositionModel, state compositionState) string {
	var lines []string
	node := func(id string) string {
		return "<" + compositionBase + "instance/" + state.rows[id].SchemaID + "/" + id + ">"
	}
	for id, row := range state.rows {
		field := m.fields[row.SchemaID]
		lines = append(lines, node(id)+" <"+compositionRDF+"type> <"+compositionBase+"schema/"+row.SchemaID+"> .",
			node(id)+" <"+compositionBase+"field/"+row.SchemaID+"/"+field+"> "+string(row.Values[field])+compositionString+" .")
	}
	for _, r := range compositionRelations {
		for _, edge := range state.edges {
			if edge.LinkID != m.ids[r.name] {
				continue
			}
			s := "<" + compositionBase + "edge/" + edge.LinkID + "/" + edge.ID + "> "
			lines = append(lines, s+"<"+compositionRDF+"type> <"+compositionRDF+"Statement> .",
				s+"<"+compositionRDF+"subject> "+node(edge.SourceID)+" .",
				s+"<"+compositionRDF+"predicate> <"+compositionBase+"link/"+edge.LinkID+"> .",
				s+"<"+compositionRDF+"object> "+node(edge.TargetID)+" .")
			for term, value := range r.annotations() {
				lines = append(lines, s+"<"+compositionBase+"vocab/"+term+"> "+strconv.Quote(value)+compositionString+" .")
			}
		}
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n") + "\n"
}

func checkCompositionPlan(t *testing.T, m compositionModel, output string) string {
	t.Helper()
	var preview struct {
		SHA256   string
		Warnings []struct{ LinkID, Message string }
		Plan     struct {
			Definitions []struct {
				IRI  string
				Link map[string]any
			}
		}
	}
	if json.Unmarshal([]byte(output), &preview) != nil || len(preview.SHA256) != 64 ||
		len(preview.Plan.Definitions) != len(m.ids) || len(preview.Warnings) != 2 {
		t.Fatal("invalid composition plan or missing switch warnings")
	}
	links := map[string]map[string]any{}
	for _, item := range preview.Plan.Definitions {
		links[item.IRI] = item.Link
	}
	warnings := map[string]string{}
	for _, w := range preview.Warnings {
		warnings[w.LinkID] = w.Message
	}
	for _, r := range compositionRelations {
		id := m.ids[r.name]
		link := links[compositionBase+"link/"+id]
		if link["composition"] != true || link["cardinality"] != r.cardinality {
			t.Fatalf("%s: composition lost in definition preview", r.name)
		}
		for key, enabled := range map[string]bool{"requiredOwner": r.required, "cascadeDeleteParts": r.cascade} {
			value, present := link[key]
			if present != enabled || present && value != true || strings.Contains(warnings[id], key) != enabled {
				t.Fatalf("%s: incorrect payload or warning for %s", r.name, key)
			}
		}
	}
	return preview.SHA256
}

type compositionImportResult struct {
	CategoryID, GroupID string
	IDs                 map[string]string
}

func checkCompositionMapping(t *testing.T, site graphSite, userID string, src compositionModel, result compositionImportResult, preview ontologyGraphReport) compositionModel {
	t.Helper()
	dst := compositionModel{result.CategoryID, map[string]string{}, map[string]string{}}
	if preview.URL != site.origin || preview.Tenant != site.tenant || preview.UserID != userID || preview.CategoryID != dst.category ||
		len(preview.Mapping) != len(src.ids)+len(src.fields) || len(preview.ETags) != len(src.ids) {
		t.Fatal("mapped preview did not pin the target site, user and definitions")
	}
	current := func(kind, name string) c.Definition {
		t.Helper()
		iri := compositionBase + kind + "/" + src.ids[name]
		id := result.IDs[iri]
		if id == "" || id == src.ids[name] || preview.Mapping[iri] != id {
			t.Fatalf("%s: missing or reused definition identity", name)
		}
		var record c.CurrentDefinition
		site.admin.request("GET", site.meta.URL+"/metadata/definitions/"+id, nil, nil, 200, &record)
		d := record.Definition
		if record.Status != "active" || record.ETag == "" || record.ETag != preview.ETags[id] || d.ID != id || d.Name != name ||
			d.TenantID != site.tenant || d.CategoryID != dst.category || d.GroupID != result.GroupID {
			t.Fatalf("%s: published definition differs from mapping", name)
		}
		dst.ids[name] = id
		return d
	}
	for _, name := range []string{wholeModel, partModel} {
		d := current("schema", name)
		old := src.ids[name]
		field := preview.Mapping[compositionBase+"field/"+old+"/"+src.fields[old]]
		if field == "" || field == src.fields[old] || d.Schema == nil || len(d.Schema.Properties) != 1 || d.Schema.Properties[0].ID != field {
			t.Fatalf("%s: incorrect field mapping", name)
		}
		dst.fields[d.ID] = field
	}
	for _, r := range compositionRelations {
		d := current("link", r.name)
		if !reflect.DeepEqual(d.Link, r.definition(dst)) {
			t.Fatalf("%s: published composition endpoints, flags, cardinality or storage changed", r.name)
		}
	}
	return dst
}

// Run separately with four fresh security_graph_ databases. All imports
// go to the independent target. Neither site issues a delete request.
func TestOntologyCompositionGraphTransfer(t *testing.T) {
	dsns := [4]string{os.Getenv("ONTOLOGY_TEST_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_DSN"),
		os.Getenv("ONTOLOGY_TEST_TARGET_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_TARGET_DATA_DSN")}
	if dsns[2] == "" && dsns[3] == "" {
		t.Skip("set both ONTOLOGY_TEST_TARGET_*_DSN variables for independent composition transfer")
	}
	opa, python := os.Getenv("ONTOLOGY_TEST_OPA_URL"), os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
	if validateBackupOPA(opa) != nil || python == "" {
		t.Fatal("composition transfer requires a loopback OPA and ONTOLOGY_TEST_IMPORT_PYTHON with RDFLib")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	stores := openGraphStores(t, ctx, dsns)
	source := startGraphSite(t, ctx, stores[0], stores[1], opa)
	target := startGraphSite(t, ctx, stores[2], stores[3], opa)
	if source.tenant == target.tenant || source.origin == target.origin || source.admin.csrf == target.admin.csrf ||
		source.admin.cookies[0].Value == target.admin.cookies[0].Value {
		t.Fatal("expected independent sites and sessions")
	}
	var session c.Session
	target.admin.request("GET", target.meta.URL+"/metadata/auth/session", nil, nil, 200, &session)
	src := seedCompositionGraph(t, source)
	sourceETags := func() map[string]string {
		t.Helper()
		tags := map[string]string{}
		for name, id := range src.ids {
			var current c.CurrentDefinition
			source.admin.request("GET", source.meta.URL+"/metadata/definitions/"+id, nil, nil, 200, &current)
			if current.Status != "active" || current.Definition.ID != id || current.Definition.Name != name || current.ETag == "" {
				t.Fatalf("%s: invalid source definition", name)
			}
			tags[id] = current.ETag
		}
		return tags
	}
	originalETags := sourceETags()
	original := readCompositionState(t, source, src)
	nodes := checkCompositionCopy(t, src, compositionState{}, compositionState{}, original)

	const (
		exportDefs  = "tools.ontology_export"
		exportFacts = "tools.ontology_facts"
		importDefs  = "tools.ontology_import"
		loadFacts   = "tools.ontology_load_facts"
	)
	dir := t.TempDir()
	run := func(site graphSite, module string, args ...string) string {
		t.Helper()
		out, err := runPythonCLI(ctx, python, module, site.certificate, site.password, args...)
		if err != nil {
			t.Fatalf("%s failed during composition transfer (output redacted)", module)
		}
		return out
	}
	reject := func(name, module string, args []string) {
		t.Helper()
		out, err := runPythonCLI(ctx, python, module, target.certificate, target.password, args...)
		var exit *exec.ExitError
		if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 || strings.Contains(out, "Traceback") {
			t.Fatalf("%s: expected a controlled rejection from %s", name, module)
		}
	}
	export := func(site graphSite, m compositionModel, module, path string, extra ...string) string {
		t.Helper()
		args := []string{"--url", site.origin, "--tenant", site.tenant, "--username", "admin", "--category", m.category,
			"--iri-base", compositionBase, "--output", path}
		run(site, module, append(args, extra...)...)
		data, err := os.ReadFile(path)
		if err != nil || len(data) == 0 {
			t.Fatal("missing composition graph export")
		}
		return string(data)
	}
	fixture := func(name, text string) string {
		t.Helper()
		path := filepath.Join(dir, name+".nt")
		if os.WriteFile(path, []byte(text), 0600) != nil {
			t.Fatalf("failed to write %s fixture", name)
		}
		return path
	}
	replace := func(name, text, old, replacement string) string {
		t.Helper()
		changed := strings.Replace(text, old, replacement, 1)
		if changed == text {
			t.Fatalf("unchanged %s fixture", name)
		}
		return fixture(name, changed)
	}

	defs, facts, receipt := filepath.Join(dir, "definitions.nt"), filepath.Join(dir, "facts.nt"), filepath.Join(dir, "import.jsonl")
	defText := export(source, src, exportDefs, defs)
	factText := export(source, src, exportFacts, facts, src.selection()...)
	checkCompositionDefinitions(t, src, defText)
	if factText != compositionFacts(src, original) {
		t.Fatal("expected only selected objects and eight exact triples per composition edge")
	}
	args := []string{defs, "--url", target.origin, "--tenant", target.tenant, "--username", "admin", "--category-name", "组合交换目标", "--group-name", "导入组合"}
	for _, r := range compositionRelations {
		args = append(args, "--managed-link", src.ids[r.name])
	}
	reject("implicit storage", importDefs, args[:len(args)-2])
	badDefs := slices.Clone(args)
	badDefs[0] = replace("missing-false", defText, "<"+compositionBase+"link/"+src.ids["常规零件"]+"> <"+compositionBase+"vocab/cascadeDeleteParts> \"false\" .\n", "")
	reject("missing explicit false", importDefs, badDefs)
	digest := checkCompositionPlan(t, src, run(target, importDefs, args...))
	var result compositionImportResult
	if json.Unmarshal([]byte(run(target, importDefs, append(args, "--apply", digest, "--receipt", receipt)...)), &result) != nil ||
		result.CategoryID == "" || result.CategoryID == src.category || result.GroupID == "" || len(result.IDs) != len(src.ids) {
		t.Fatal("incomplete composition publication")
	}

	type report struct {
		ontologyGraphReport
		CompositionEdges, TreeEdges, DagEdges int
	}
	load := func(path string, m compositionModel, extra ...string) []string {
		args := []string{path, "--url", target.origin, "--tenant", target.tenant, "--username", "admin", "--category", result.CategoryID,
			"--iri-base", compositionBase, "--batch", c.NewID()}
		return append(append(args, m.selection()...), extra...)
	}
	check := func(args []string) report {
		t.Helper()
		var out report
		if json.Unmarshal([]byte(run(target, loadFacts, args...)), &out) != nil || len(out.Plan) != 64 ||
			out.Batch != args[slices.Index(args, "--batch")+1] || out.Objects != len(original.rows) || out.Links != len(original.edges) ||
			out.CompositionEdges != out.Links || out.TreeEdges != 0 || out.DagEdges != 0 || out.PropertyEdges != 0 ||
			out.PropertyValues != 0 || out.Intervals != 0 || out.Unbounded != 0 ||
			out.Committed != slices.Contains(args, "--apply") || (out.Replayed != nil) != out.Committed {
			t.Fatal("invalid composition report or edge classification")
		}
		return out
	}
	mapped := load(facts, src, "--definitions", defs, "--definition-receipt", receipt, "--user-id", session.User.ID)
	preview := check(mapped)
	dst := checkCompositionMapping(t, target, session.User.ID, src, result, preview.ontologyGraphReport)

	// Reject in preview so a stale --apply digest cannot hide a validation gap.
	unselected := slices.Index(mapped, src.ids["常规零件"])
	withoutRequired := slices.Delete(slices.Clone(mapped), unselected-1, unselected+1)
	reject("unselected Link", loadFacts, withoutRequired)
	// Removing the selection and all its edges cannot waive the model requirement.
	remaining := maps.Clone(original.edges)
	for id, edge := range remaining {
		if edge.LinkID == src.ids["常规零件"] {
			delete(remaining, id)
		}
	}
	withoutRequired[0] = fixture("unselected-required", compositionFacts(src, compositionState{original.rows, remaining}))
	reject("unselected required owner", loadFacts, withoutRequired)
	// Keep both graphs consistent with each other so only the receipt disagrees.
	changed := slices.Clone(mapped)
	changed[slices.Index(mapped, "--definitions")+1] = replace("changed-definition", defText,
		"vocab/cascadeDeleteParts> \"true\" .", "vocab/cascadeDeleteParts> \"false\" .")
	changed[0] = replace("changed-facts", factText,
		"vocab/cascadeDeleteParts> \"true\""+compositionString, "vocab/cascadeDeleteParts> \"false\""+compositionString)
	reject("changed definition receipt binding", loadFacts, changed)
	for _, tc := range []struct{ term, from, to string }{
		{"composition", "true", "false"}, {"compositionCardinality", "1:N", "1:1"},
		{"requiredOwner", "true", "false"}, {"cascadeDeleteParts", "true", "false"},
	} {
		prefix := "vocab/" + tc.term + "> "
		bad := slices.Clone(mapped)
		bad[0] = replace(tc.term, factText, prefix+strconv.Quote(tc.from)+compositionString, prefix+strconv.Quote(tc.to)+compositionString)
		reject(tc.term, loadFacts, bad)
	}
	bad := slices.Clone(mapped)
	bad[0] = replace("plain-flag", factText, "vocab/requiredOwner> \"false\""+compositionString, "vocab/requiredOwner> \"false\"")
	reject("untyped flag", loadFacts, bad)
	rejectEdges := func(name string, edges map[string]c.LinkInstance) {
		t.Helper()
		args := slices.Clone(mapped)
		args[0] = fixture(name, compositionFacts(src, compositionState{original.rows, edges}))
		reject(name, loadFacts, args)
	}
	// Drop a whole Statement, retaining the required part and its field.
	orphan := maps.Clone(original.edges)
	for id, edge := range orphan {
		if edge.TargetID == nodes["z"] {
			delete(orphan, id)
		}
	}
	rejectEdges("missing-owner", orphan)
	conflicts := []struct{ name, link, from, to string }{
		{"second-owner", "专用零件", "c", "x"},
		{"one-to-one", "下级总成", "a", "c"},
		{"cycle", "下级总成", "b", "a"},
	}
	for _, tc := range conflicts {
		edges := maps.Clone(original.edges)
		id := c.NewID()
		edges[id] = c.LinkInstance{ID: id, LinkID: src.ids[tc.link], SourceID: nodes[tc.from], TargetID: nodes[tc.to]}
		rejectEdges(tc.name, edges)
	}
	empty := readCompositionState(t, target, dst)
	if len(empty.rows) != 0 {
		t.Fatal("preview or rejected input created target objects")
	}
	apply := func(args []string, plan report, before compositionState) compositionState {
		t.Helper()
		args = append(slices.Clone(args), "--apply", plan.Plan)
		commit := func(replay bool) compositionState {
			t.Helper()
			out := check(args)
			if out.Plan != plan.Plan || out.Replayed == nil || *out.Replayed != replay ||
				!reflect.DeepEqual(out.Mapping, plan.Mapping) || !reflect.DeepEqual(out.ETags, plan.ETags) {
				t.Fatal("commit or replay differs from confirmed composition plan")
			}
			return readCompositionState(t, target, dst)
		}
		initial := commit(false)
		fresh := checkCompositionCopy(t, dst, original, before, initial)
		part := dst.ids[partModel]
		target.admin.request("POST", target.data.URL+"/data/schemas/"+part+"/instances", c.WriteRequest{
			IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{dst.fields[part]: raw("无归属")}}, nil, 409, nil)
		for _, tc := range conflicts {
			target.admin.request("POST", target.data.URL+"/data/links/"+dst.ids[tc.link]+"/instances",
				c.LinkWriteRequest{SourceID: fresh[tc.from], TargetID: fresh[tc.to]}, nil, 409, nil)
		}
		if !reflect.DeepEqual(commit(true), initial) {
			t.Fatal("rejected writes or replay changed objects, edges or ETags")
		}
		return initial
	}
	t.Log("applying and replaying the mapped composition graph")
	first := apply(mapped, preview, empty)
	t.Log("copying and replaying the target graph within its current model")
	localFacts := filepath.Join(dir, "local.nt")
	if export(target, dst, exportFacts, localFacts, dst.selection()...) != compositionFacts(dst, first) {
		t.Fatal("target re-export differs from its mapped composition graph")
	}
	local := load(localFacts, dst)
	localPreview := check(local)
	if !reflect.DeepEqual(readCompositionState(t, target, dst), first) {
		t.Fatal("same-model preview changed the mapped graph")
	}
	apply(local, localPreview, first)
	if !maps.Equal(sourceETags(), originalETags) || !reflect.DeepEqual(readCompositionState(t, source, src), original) ||
		export(source, src, exportDefs, defs+".after") != defText ||
		export(source, src, exportFacts, facts+".after", src.selection()...) != factText {
		t.Fatal("composition transfer changed source identities, ETags, definitions or facts")
	}
}
