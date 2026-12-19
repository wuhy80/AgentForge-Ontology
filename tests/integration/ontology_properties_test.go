package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func seedOntologyProperties(t *testing.T, site graphSite, create func(c.Definition) string, a, b, first, second string) (string, []c.LinkProperty) {
	t.Helper()
	props := []c.LinkProperty{
		{ID: c.NewID(), Name: "金额", DataType: "decimal"},
		{ID: c.NewID(), Name: "数量", DataType: "int64"},
		{ID: c.NewID(), Name: "标志", DataType: "boolean"},
		{ID: c.NewID(), Name: "备注", DataType: "string"},
		{ID: c.NewID(), Name: "未填写", DataType: "string"},
	}
	link := create(c.Definition{Kind: c.KindLink, Name: "映射附加信息", Link: &c.Link{SourceSchemaID: a, TargetSchemaID: b,
		ForwardName: "信息指向", ReverseName: "信息来源", Cardinality: "1:N", OnDelete: "restrict",
		StorageBinding: &c.LinkStorageBinding{Mode: "managed"}, Properties: props}})
	site.admin.request("POST", site.data.URL+"/data/links/"+link+"/instances", c.LinkWriteRequest{
		SourceID: first, TargetID: second, Values: map[string]json.RawMessage{
			props[0].ID: raw("9007199254740993.123456789012"), props[1].ID: raw("-9223372036854775808"),
			props[2].ID: raw(false), props[3].ID: raw("原样文本"),
		}}, nil, 201, nil)
	return link, props
}

// Mixed graphs must not even submit the writable subset of the transaction.
func verifyOntologyPropertyPreview(t *testing.T, ctx context.Context, python string, site graphSite,
	base, oldLink, link, a, b string, props []c.LinkProperty, args []string) {
	t.Helper()
	graph, err := os.ReadFile(args[0])
	if err != nil {
		t.Fatal("read property facts")
	}
	for i, token := range []string{`"9007199254740993.123456789012"^^<http://www.w3.org/2001/XMLSchema#decimal>`,
		`"-9223372036854775808"^^<http://www.w3.org/2001/XMLSchema#long>`, `"false"^^<http://www.w3.org/2001/XMLSchema#boolean>`,
		`"原样文本"^^<http://www.w3.org/2001/XMLSchema#string>`, "<" + base + "vocab/unset/string>"} {
		if bytes.Count(graph, []byte("<"+base+"linkProperty/"+oldLink+"/"+props[i].ID+"> "+token+" .")) != 1 {
			t.Fatal("incomplete or imprecise relationship properties")
		}
	}
	const module = "tools.ontology_load_facts"
	out, err := runPythonCLI(ctx, python, module, site.certificate, site.password, args...)
	var preview struct {
		Plan                                          string
		CanApply                                      *bool
		PropertyEdges, PropertyValues, Links, Objects int
		Mapping                                       map[string]string
	}
	if err != nil || json.Unmarshal([]byte(out), &preview) != nil || preview.CanApply == nil || *preview.CanApply ||
		len(preview.Plan) != 64 || preview.PropertyEdges != 1 || preview.PropertyValues != 4 || preview.Links != 5 ||
		preview.Objects != 2 || strings.Contains(out, "9007199254740993") {
		t.Fatal("invalid preview of non-atomic property graph")
	}
	if slices.Contains(args, "--definition-receipt") {
		if link == "" || link == oldLink || preview.Mapping[base+"link/"+oldLink] != link {
			t.Fatal("missing property Link mapping")
		}
		var current c.CurrentDefinition
		site.admin.request("GET", site.meta.URL+"/metadata/definitions/"+link, nil, nil, 200, &current)
		l := current.Definition.Link
		if current.Status != "active" || l == nil || l.SourceSchemaID != a || l.TargetSchemaID != b ||
			l.Cardinality != "1:N" || l.Temporal || l.StorageBinding == nil || l.StorageBinding.Mode != "managed" || len(l.Properties) != len(props) {
			t.Fatal("property Link definition mismatch")
		}
		for i, original := range props {
			p := l.Properties[i]
			if p.Name != original.Name || p.DataType != original.DataType || p.ID == "" || p.ID == original.ID ||
				preview.Mapping[base+"linkProperty/"+oldLink+"/"+original.ID] != p.ID {
				t.Fatal("property binding or declaration order changed")
			}
		}
	}
	out, err = runPythonCLI(ctx, python, module, site.certificate, site.password, append(args, "--apply", preview.Plan)...)
	if err == nil || !strings.Contains(out, "事务不支持关系属性") {
		t.Fatal("property graph should fail before transaction submission")
	}
}
