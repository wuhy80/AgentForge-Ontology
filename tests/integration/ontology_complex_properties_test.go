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

var propertyFeatures = []string{"成员顺序", "整体归属", "有效时段", "节点树", "节点图", "范围树", "范围图"}

type featureModel struct {
	scopedModel
	props map[string][]c.LinkProperty
}

func (m featureModel) definition(name string) *c.Link {
	link := topologyRelation{name: name, cardinality: "1:N"}.definition(m.schema)
	switch name {
	case "成员顺序":
		link.Ordered, link.Cardinality = true, "N:M"
	case "整体归属":
		link.Composition, link.CascadeDeleteParts = true, true
	case "有效时段":
		link.Temporal, link.Cardinality = true, "1:1"
	case "节点树", "范围树":
		link.Topology = "tree"
	case "节点图", "范围图":
		link.Topology, link.Cardinality = "dag", "N:M"
	}
	if name == "范围树" || name == "范围图" {
		link.ContextSchemaID = m.scope
	}
	link.Properties = m.props[name]
	return link
}

func (m featureModel) selection() []string {
	args := []string{"--select", m.schema, m.field, "--select", m.scope, m.scopeField}
	for _, name := range propertyFeatures {
		args = append(args, "--link", m.links[name])
	}
	return args
}

const featureBoundary = "2001-01-01T00:00:00.123456Z"

type featureFact struct {
	scopedKey
	start, end string
}

func featureFacts() []featureFact {
	// The two touching intervals share both endpoints. Attribute values
	// distinguish them, just as they distinguish repeated pairs across scopes.
	facts := []featureFact{
		{scopedKey{"有效时段", "", "甲", "乙"}, "2000-01-01T00:00:00.000001Z", featureBoundary},
		{scopedKey{"有效时段", "", "甲", "乙"}, featureBoundary, ""},
	}
	for _, a := range append([]scopedKey{
		{"成员顺序", "", "甲", "乙"}, {"成员顺序", "", "甲", "丙"},
		{"整体归属", "", "甲", "乙"}, {"整体归属", "", "甲", "丙"},
		{"节点树", "", "甲", "乙"}, {"节点树", "", "乙", "丙"},
		{"节点图", "", "甲", "丙"}, {"节点图", "", "乙", "丙"},
	}, scopedArcs...) {
		facts = append(facts, featureFact{scopedKey: a})
	}
	return facts
}

func (f featureFact) request(m featureModel, ids map[string]string) c.LinkWriteRequest {
	req := c.LinkWriteRequest{SourceID: ids[f.from], TargetID: ids[f.to], ContextID: ids[f.scope], ValidFrom: f.start, ValidTo: f.end}
	if f.link == "整体归属" && f.to == "丙" {
		return req // all five fields unset
	}
	props := m.props[f.link]
	req.Values = ontologyEdgeValues(props)
	req.Values[props[3].ID] = raw(f.link + f.scope + f.from + f.to + f.start)
	return req
}

func seedFeatureGraph(t *testing.T, site graphSite) (featureModel, string) {
	t.Helper()
	var cat, group c.Organization
	site.admin.request("POST", site.meta.URL+"/metadata/categories", map[string]string{"name": "多特性属性交换源"}, nil, 201, &cat)
	site.admin.request("POST", site.meta.URL+"/metadata/groups", map[string]string{"name": "属性分组", "categoryId": cat.ID}, nil, 201, &group)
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
	var m featureModel
	m.category, m.links, m.props = cat.ID, map[string]string{}, map[string][]c.LinkProperty{}
	m.schema, m.field = model("属性节点", "甲", "乙", "丙")
	m.scope, m.scopeField = model("业务范围", "东", "西")
	for _, name := range propertyFeatures {
		m.props[name] = []c.LinkProperty{
			{ID: c.NewID(), Name: "金额", DataType: "decimal"}, {ID: c.NewID(), Name: "数量", DataType: "int64"},
			{ID: c.NewID(), Name: "标志", DataType: "boolean"}, {ID: c.NewID(), Name: "备注", DataType: "string"},
			{ID: c.NewID(), Name: "未填写", DataType: "string"},
		}
		m.links[name] = publish(c.Definition{Kind: c.KindLink, Name: name, Link: m.definition(name)})
	}
	var ordered []c.LinkInstance
	for _, f := range featureFacts() {
		var e c.LinkInstance
		site.admin.request("POST", site.data.URL+"/data/links/"+m.links[f.link]+"/instances", f.request(m, ids), nil, 201, &e)
		if f.link == "成员顺序" {
			ordered = append(ordered, e)
		}
	}
	// Always oppose statement UUID order so an accidental sort is observable.
	first := "乙"
	if ordered[0].ID < ordered[1].ID {
		path := site.data.URL + "/data/links/" + m.links["成员顺序"] + "/order"
		var page c.LinkOrderPage
		site.admin.request("GET", path+"?sourceId="+ids["甲"], nil, nil, 200, &page)
		site.admin.request("PUT", path, c.LinkOrderChange{SourceID: ids["甲"], EdgeID: ordered[1].ID, BeforeID: ordered[0].ID},
			map[string]string{"If-Match": strconv.Quote(page.ETag)}, 200, nil)
		first = "丙"
	}
	return m, first
}

type featureGraph struct {
	rows   map[string]c.Instance
	edges  map[string]c.LinkInstance
	orders map[string]c.LinkOrderPage
}

func readFeatureGraph(t *testing.T, site graphSite, m featureModel) featureGraph {
	t.Helper()
	nodes := readTopologyState(t, site, topologyModel{schema: m.schema, field: m.field}).rows
	scopes := readTopologyState(t, site, topologyModel{schema: m.scope, field: m.scopeField}).rows
	g := featureGraph{rows: maps.Clone(nodes), orders: map[string]c.LinkOrderPage{}}
	maps.Copy(g.rows, scopes)
	for _, direction := range []string{"out", "in"} {
		edges := map[string]c.LinkInstance{}
		for _, name := range propertyFeatures {
			link := m.definition(name)
			path := site.data.URL + "/data/links/" + m.links[name]
			var fields []string
			for _, p := range link.Properties {
				fields = append(fields, p.ID)
			}
			contexts := []string{""}
			if link.ContextSchemaID != "" {
				contexts = slices.Collect(maps.Keys(scopes))
			}
			for _, scope := range contexts {
				extra := ""
				if scope != "" {
					extra = "&contextId=" + scope
				}
				if link.Temporal {
					extra = "&allIntervals=true"
				}
				for anchor := range nodes {
					var page struct {
						Data             []c.LinkInstance
						HasMore          bool
						NextCursor, AsOf string
						ReadableFields   []string
					}
					site.admin.request("GET", path+"/instances?limit=10&direction="+direction+"&instanceId="+anchor+extra, nil, nil, 200, &page)
					if page.HasMore || page.NextCursor != "" || page.AsOf != "" || !slices.Equal(page.ReadableFields, fields) {
						t.Fatalf("%s: incomplete property page", name)
					}
					for _, e := range page.Data {
						if e.ID == "" || edges[e.ID].ID != "" || e.ETag == "" || e.LinkID != m.links[name] || e.ContextID != scope ||
							direction == "out" && e.SourceID != anchor || direction == "in" && e.TargetID != anchor {
							t.Fatalf("%s: duplicate or misdirected edge", name)
						}
						edges[e.ID] = e
					}
					if link.Ordered && direction == "out" && len(page.Data) > 0 {
						var order c.LinkOrderPage
						site.admin.request("GET", path+"/order?sourceId="+anchor+"&direction=asc&limit=100", nil, nil, 200, &order)
						if !order.Complete || order.HasMore || order.NextCursor != "" || order.ETag == "" || !slices.Equal(order.ReadableFields, fields) ||
							len(order.Data) != 2 || order.Data[0].PreviousEdgeID != "" || order.Data[0].NextEdgeID != order.Data[1].ID ||
							order.Data[1].PreviousEdgeID != order.Data[0].ID || order.Data[1].NextEdgeID != "" {
							t.Fatal("incomplete ordered membership")
						}
						for _, item := range order.Data {
							if item.LinkID != m.links[name] || item.SourceID != anchor || !reflect.DeepEqual(item.LinkInstance, edges[item.ID]) {
								t.Fatal("ordered member values differ from direct read")
							}
						}
						g.orders[anchor] = order
					}
				}
			}
		}
		if direction == "in" && !reflect.DeepEqual(edges, g.edges) {
			t.Fatal("inbound and outbound property reads differ")
		}
		g.edges = edges
	}
	return g
}

func checkFeatureCopy(t *testing.T, m featureModel, first string, source, before, after featureGraph) {
	t.Helper()
	if len(after.rows) != len(before.rows)+5 || len(after.edges) != len(before.edges)+len(featureFacts()) || len(after.orders) != len(before.orders)+1 {
		t.Fatal("expected one complete new property graph")
	}
	for id, row := range before.rows {
		if !reflect.DeepEqual(after.rows[id], row) || !reflect.DeepEqual(after.orders[id], before.orders[id]) {
			t.Fatal("existing object or order changed")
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
		if source.rows[id].ID != "" || json.Unmarshal(row.Values[field], &label) != nil || ids[label] != "" {
			t.Fatal("invalid or reused object identity")
		}
		ids[label] = id
	}
	order := after.orders[ids["甲"]].Data
	if len(order) != 2 || order[0].TargetID != ids[first] || order[0].ID == order[1].ID {
		t.Fatal("business order lost")
	}
	fresh := maps.Clone(after.edges)
	for id, e := range before.edges {
		if !reflect.DeepEqual(fresh[id], e) {
			t.Fatal("existing property edge changed")
		}
		delete(fresh, id)
	}
	for _, f := range featureFacts() {
		want := f.request(m, ids)
		found := false
		for id, e := range fresh {
			if e.LinkID != m.links[f.link] || e.SourceID != want.SourceID || e.TargetID != want.TargetID || e.ContextID != want.ContextID ||
				e.ValidFrom != want.ValidFrom || e.ValidTo != want.ValidTo {
				continue
			}
			if source.edges[id].ID != "" || !reflect.DeepEqual(e.Values, want.Values) {
				t.Fatalf("%s: reused edge, imprecise or misbound values", f.link)
			}
			delete(fresh, id)
			found = true
			break
		}
		if !found {
			t.Fatalf("%s: missing directed edge, interval or context", f.link)
		}
	}
}

// Compare the entire Link after translating the schema, context and property
// identities. The fifth field must be mapped even though it has no values.
func mappedFeatureModel(t *testing.T, site graphSite, src featureModel, result topologyImportResult, p ontologyGraphReport) featureModel {
	t.Helper()
	var dst featureModel
	dst.category, dst.links, dst.props = result.CategoryID, map[string]string{}, map[string][]c.LinkProperty{}
	mapped := func(path, old string) string {
		t.Helper()
		id := p.Mapping[topologyBase+path+"/"+old]
		if id == "" || id == old {
			t.Fatalf("missing or reused %s ID", path)
		}
		return id
	}
	current := func(kind, old string) c.Definition {
		t.Helper()
		id := mapped(kind, old)
		var rec c.CurrentDefinition
		site.admin.request("GET", site.meta.URL+"/metadata/definitions/"+id, nil, nil, 200, &rec)
		d := rec.Definition
		if result.IDs[topologyBase+kind+"/"+old] != id || rec.Status != "active" || rec.ETag == "" || rec.ETag != p.ETags[id] ||
			d.ID != id || d.CategoryID != dst.category || d.GroupID != result.GroupID || d.TenantID != site.tenant {
			t.Fatal("incorrect property graph publication")
		}
		return d
	}
	model := func(old, field string) (string, string) {
		t.Helper()
		d := current("schema", old)
		key := mapped("field/"+old, field)
		if d.Schema == nil || len(d.Schema.Properties) != 1 || d.Schema.Properties[0].ID != key {
			t.Fatal("incorrect schema field remapping")
		}
		return d.ID, key
	}
	dst.schema, dst.field = model(src.schema, src.field)
	dst.scope, dst.scopeField = model(src.scope, src.scopeField)
	for _, name := range propertyFeatures {
		old := src.links[name]
		d := current("link", old)
		dst.links[name] = d.ID
		var fields []string
		for _, prop := range src.props[name] {
			prop.ID = mapped("linkProperty/"+old, prop.ID)
			dst.props[name] = append(dst.props[name], prop)
			fields = append(fields, prop.ID)
		}
		if d.Name != name || !reflect.DeepEqual(d.Link, dst.definition(name)) {
			t.Fatalf("%s: changed feature or attribute declarations", name)
		}
		if d.Link.ContextSchemaID != "" {
			var caps c.LinkWriteCapabilities
			path := site.data.URL + "/data/links/" + d.ID + "/write-capabilities"
			site.admin.request("GET", path, nil, nil, 422, nil)
			site.admin.request("GET", path+"?contextSchemaId="+dst.schema, nil, nil, 422, nil)
			site.admin.request("GET", path+"?contextSchemaId="+dst.scope, nil, nil, 200, &caps)
			if caps.LinkID != d.ID || caps.ContextSchemaID != dst.scope || !caps.CanQuery || !caps.CanCreate ||
				!slices.Equal(caps.ReadableFields, fields) || !slices.Equal(caps.WritableFields, fields) {
				t.Fatalf("%s: incomplete scoped property grants", name)
			}
		}
	}
	return dst
}

func checkFeatureRDF(t *testing.T, m featureModel, g featureGraph, defs, facts string) {
	t.Helper()
	for _, name := range propertyFeatures {
		link := m.definition(name)
		id := m.links[name]
		prefix := "<" + topologyBase + "link/" + id + "> <" + topologyBase + "vocab/"
		feature := "topology"
		switch {
		case link.Ordered:
			feature = "ordered"
		case link.Temporal:
			feature = "temporal"
		case link.Composition:
			feature = "composition"
		}
		card := strconv.Quote(link.Cardinality)
		for _, term := range []string{feature + "Cardinality", "propertyCardinality"} {
			if strings.Count(defs, prefix+term+"> "+card+" .\n") != 1 {
				t.Fatalf("%s: missing %s", name, term)
			}
		}
		for _, prop := range link.Properties {
			iri := "<" + topologyBase + "linkProperty/" + id + "/" + prop.ID + ">"
			if strings.Count(defs, prefix+"linkProperty> "+iri+" .\n") != 1 {
				t.Fatalf("%s: property not declared", name)
			}
		}
		for _, e := range g.edges {
			if e.LinkID != id {
				continue
			}
			s := "<" + topologyBase + "edge/" + id + "/" + e.ID + "> "
			// The six property statements supplement the complete original edge.
			original := 6
			switch {
			case link.Composition:
				original = 8
			case link.Ordered || link.ContextSchemaID != "":
				original = 7
			}
			tag := s + "<" + topologyBase + "vocab/"
			if strings.Count(facts, s) != original+1+len(link.Properties) ||
				!strings.Contains(facts, tag+"propertyCardinality> "+card+topologyString+" .\n") ||
				!link.Temporal && !strings.Contains(facts, tag+feature+"Cardinality> "+card+topologyString+" .\n") ||
				e.ContextID != "" && !strings.Contains(facts, scopedContextTriple(e, m.scope, e.ContextID)) {
				t.Fatalf("%s: incomplete property or feature statements", name)
			}
			for _, prop := range link.Properties {
				value := "<" + topologyBase + "vocab/unset/" + prop.DataType + ">"
				if v, ok := e.Values[prop.ID]; ok {
					kind, token := prop.DataType, string(v)
					if kind == "int64" {
						kind = "long"
					}
					if kind == "boolean" {
						token = strconv.Quote(token)
					}
					value = token + "^^<http://www.w3.org/2001/XMLSchema#" + kind + ">"
				}
				if strings.Count(facts, s+"<"+topologyBase+"linkProperty/"+id+"/"+prop.ID+"> "+value+" .\n") != 1 {
					t.Fatalf("%s: missing or imprecise %s", name, prop.Name)
				}
			}
		}
	}
}

// Run separately against four fresh security_graph_ stores.
func TestOntologyComplexPropertyGraphTransfer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	source, target, python := openIndependentGraphSites(t, ctx)
	var session c.Session
	target.admin.request("GET", target.meta.URL+"/metadata/auth/session", nil, nil, 200, &session)
	var caps struct{ TransactionLinkProperties, TransactionComplexLinkProperties, TransactionLinkContextRefs bool }
	target.admin.request("GET", target.data.URL+"/data/capabilities", nil, nil, 200, &caps)
	if !caps.TransactionLinkProperties || !caps.TransactionComplexLinkProperties || !caps.TransactionLinkContextRefs {
		t.Fatal("incomplete transaction capabilities")
	}
	src, first := seedFeatureGraph(t, source)
	original := readFeatureGraph(t, source, src)
	checkFeatureCopy(t, src, first, featureGraph{}, featureGraph{}, original)

	dir := t.TempDir()
	run := func(site graphSite, module string, args []string) string {
		t.Helper()
		out, err := runPythonCLI(ctx, python, module, site.certificate, site.password, args...)
		if err != nil {
			t.Fatalf("%s failed during property transfer (output redacted)", module)
		}
		return out
	}
	export := func(site graphSite, m featureModel, g featureGraph, prefix string) (string, string) {
		t.Helper()
		read := func(module, file string, extra ...string) string {
			t.Helper()
			path := filepath.Join(dir, prefix+file)
			args := []string{"--url", site.origin, "--tenant", site.tenant, "--username", "admin", "--category", m.category, "--iri-base", topologyBase, "--output", path}
			run(site, module, append(args, extra...))
			data, err := os.ReadFile(path)
			if err != nil || len(data) == 0 {
				t.Fatal("missing property graph export")
			}
			return string(data)
		}
		defs := read("tools.ontology_export", "definitions.nt")
		facts := read("tools.ontology_facts", "facts.nt", m.selection()...)
		checkFeatureRDF(t, m, g, defs, facts)
		return defs, facts
	}
	const importDefs, loadFacts = "tools.ontology_import", "tools.ontology_load_facts"
	defText, factText := export(source, src, original, "")
	defs, receipt := filepath.Join(dir, "definitions.nt"), filepath.Join(dir, "receipt.jsonl")
	args := []string{defs, "--url", target.origin, "--tenant", target.tenant, "--username", "admin", "--category-name", "属性特性交换目标", "--group-name", "关系属性"}
	for _, name := range propertyFeatures {
		args = append(args, "--managed-link", src.links[name])
	}
	reject := func(module, name string, args []string, text, old, replacement string) {
		t.Helper()
		bad := slices.Clone(args)
		bad[0] = filepath.Join(dir, name+".nt")
		changed := strings.Replace(text, old, replacement, 1)
		if changed == text || os.WriteFile(bad[0], []byte(changed), 0600) != nil {
			t.Fatalf("invalid %s fixture", name)
		}
		out, err := runPythonCLI(ctx, python, module, target.certificate, target.password, bad...)
		var exit *exec.ExitError
		if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 || strings.Contains(out, "Traceback") {
			t.Fatalf("%s: expected controlled rejection", name)
		}
	}
	reject(importDefs, "definition-cardinality", args, defText, "orderedCardinality> \"N:M\"", "orderedCardinality> \"1:N\"")
	var plan struct{ SHA256 string }
	var result topologyImportResult
	if json.Unmarshal([]byte(run(target, importDefs, args)), &plan) != nil || len(plan.SHA256) != 64 ||
		json.Unmarshal([]byte(run(target, importDefs, append(args, "--apply", plan.SHA256, "--receipt", receipt))), &result) != nil ||
		result.CategoryID == "" || result.CategoryID == src.category || result.GroupID == "" || len(result.IDs) != len(propertyFeatures)+2 {
		t.Fatal("invalid property graph publication")
	}

	type report struct {
		ontologyGraphReport
		OrderedEdges, CompositionEdges, TreeEdges, DagEdges, ContextEdges int
		ComplexPropertyEdges                                              int
	}
	load := func(m featureModel, file string, extra ...string) []string {
		base := []string{filepath.Join(dir, file), "--url", target.origin, "--tenant", target.tenant, "--username", "admin",
			"--category", result.CategoryID, "--iri-base", topologyBase, "--batch", c.NewID()}
		return append(append(base, m.selection()...), extra...)
	}
	check := func(args []string) report {
		t.Helper()
		var out report
		if json.Unmarshal([]byte(run(target, loadFacts, args)), &out) != nil || len(out.Plan) != 64 || !out.CanApply ||
			out.Batch != args[slices.Index(args, "--batch")+1] || out.Objects != 5 || out.Links != len(original.edges) ||
			out.PropertyEdges != out.Links || out.ComplexPropertyEdges != out.Links || out.PropertyValues != 4*(out.Links-1) ||
			out.Intervals != 2 || out.Unbounded != 1 ||
			out.OrderedEdges != 2 || out.CompositionEdges != 2 || out.TreeEdges != 6 || out.DagEdges != 7 || out.ContextEdges != 9 ||
			out.Committed != slices.Contains(args, "--apply") || (out.Replayed != nil) != out.Committed {
			t.Fatal("incorrect property or feature counts and transaction status")
		}
		return out
	}
	mapped := load(src, "facts.nt", "--definitions", defs, "--definition-receipt", receipt, "--user-id", session.User.ID)
	preview := check(mapped)
	if preview.URL != target.origin || preview.Tenant != target.tenant || preview.CategoryID != result.CategoryID || preview.UserID != session.User.ID ||
		len(preview.Mapping) != len(result.IDs)+2+5*len(propertyFeatures) || len(preview.ETags) != len(result.IDs) {
		t.Fatal("incomplete mapping of property graph")
	}
	dst := mappedFeatureModel(t, target, src, result, preview.ontologyGraphReport)

	// Preview failures must not depend on a stale confirmation digest.
	reject(loadFacts, "property-cardinality", mapped, factText, "propertyCardinality> \"1:1\"", "propertyCardinality> \"N:M\"")
	reject(loadFacts, "wrong-unset", mapped, factText, "vocab/unset/string>", "vocab/unset/decimal>")
	reject(loadFacts, "overflow", mapped, factText, "-9223372036854775808", "-9223372036854775809")
	reject(loadFacts, "duplicate-position", mapped, factText, "ordinal> \"2\"", "ordinal> \"1\"")
	reject(loadFacts, "overlap", mapped, factText, "validFrom> \""+featureBoundary, "validFrom> \"2001-01-01T00:00:00.123455Z")
	reject(loadFacts, "composition-switch", mapped, factText, "cascadeDeleteParts> \"true\"", "cascadeDeleteParts> \"false\"")
	reject(loadFacts, "wrong-property-owner", mapped, factText, "linkProperty/"+src.links["范围图"]+"/"+src.props["范围图"][0].ID,
		"linkProperty/"+src.links["节点图"]+"/"+src.props["节点图"][0].ID)
	for _, edge := range original.edges {
		if edge.LinkID == src.links["范围树"] {
			reject(loadFacts, "wrong-context", mapped, factText, scopedContextTriple(edge, src.scope, edge.ContextID),
				scopedContextTriple(edge, src.schema, edge.SourceID))
			break
		}
	}
	reject(loadFacts, "changed-amount", append(slices.Clone(mapped), "--apply", preview.Plan), factText, "9007199254740993.123456789012", "9007199254740993.123456789013")

	apply := func(args []string, p report, before featureGraph) featureGraph {
		t.Helper()
		args = append(slices.Clone(args), "--apply", p.Plan)
		commit := func(replay bool) featureGraph {
			t.Helper()
			out := check(args)
			if out.Plan != p.Plan || out.Replayed == nil || *out.Replayed != replay ||
				!reflect.DeepEqual(out.Mapping, p.Mapping) || !reflect.DeepEqual(out.ETags, p.ETags) {
				t.Fatal("property transfer differs from confirmed plan")
			}
			return readFeatureGraph(t, target, dst)
		}
		created := commit(false)
		checkFeatureCopy(t, dst, first, original, before, created)
		if !reflect.DeepEqual(commit(true), created) {
			t.Fatal("replay changed values, identity, order or ETags")
		}
		return created
	}
	empty := readFeatureGraph(t, target, dst)
	if len(empty.rows) != 0 {
		t.Fatal("preview or rejected input created target objects")
	}
	copied := apply(mapped, preview, empty)
	export(target, dst, copied, "local-")
	local := load(dst, "local-facts.nt")
	localPreview := check(local)
	if !reflect.DeepEqual(readFeatureGraph(t, target, dst), copied) {
		t.Fatal("local preview changed the mapped graph")
	}
	apply(local, localPreview, copied)
	afterDefs, afterFacts := export(source, src, original, "after-")
	if afterDefs != defText || afterFacts != factText || !reflect.DeepEqual(readFeatureGraph(t, source, src), original) {
		t.Fatal("transfer changed source definitions, values, intervals, membership or ETags")
	}
}
