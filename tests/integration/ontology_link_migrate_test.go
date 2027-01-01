package integration_test

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const migrationLinkName = "书架存放图书"

func linkMigrationFixture(admin *publicSecurityHTTP, data *httptest.Server, properties []c.LinkProperty) migrationFixture {
	dataURL := data.URL
	return func(source, sourceGroup, target, originalGroup string,
		publish func(c.Definition) c.CurrentDefinition) (c.CurrentDefinition, migrationCheck) {
		model := func(category, group, name string) c.CurrentDefinition {
			return publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: name,
				Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
					Properties: []c.Property{{ID: c.NewID(), Name: "名称", DataType: "string", Nullable: true}}}})
		}
		shelf := model(source, sourceGroup, "书架")
		book := model(source, sourceGroup, "图书")
		original := publish(c.Definition{CategoryID: source, GroupID: sourceGroup, Kind: c.KindLink, Name: migrationLinkName,
			Link: &c.Link{SourceSchemaID: shelf.Definition.ID, TargetSchemaID: book.Definition.ID, ForwardName: "存放", ReverseName: "所在书架",
				Cardinality: "1:N", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}, Properties: properties}})
		existing := model(target, originalGroup, "书架")
		return existing, func(t *testing.T, current map[string]c.CurrentDefinition, newGroup string) {
			left, right, relation := current["书架"].Definition, current["图书"].Definition, current[migrationLinkName].Definition
			link := relation.Link
			if left.ID != existing.Definition.ID || current["书架"].ETag != existing.ETag || left.GroupID != originalGroup ||
				left.ID == shelf.Definition.ID || right.ID == book.Definition.ID || right.GroupID != newGroup ||
				relation.ID == original.Definition.ID || relation.GroupID != newGroup || link == nil ||
				link.SourceSchemaID != left.ID || link.TargetSchemaID != right.ID || link.Cardinality != "1:N" ||
				link.ForwardName != "存放" || link.ReverseName != "所在书架" || link.OnDelete != "restrict" ||
				link.StorageBinding == nil || link.StorageBinding.Mode != "managed" || len(link.Properties) != len(properties) {
				t.Fatal("migrated Link did not preserve the reviewed semantics and target-local endpoints")
			}
			seen := map[string]bool{}
			for i, p := range link.Properties {
				if p.ID == "" || seen[p.ID] || p.Name != properties[i].Name || p.DataType != properties[i].DataType ||
					slices.ContainsFunc(properties, func(src c.LinkProperty) bool { return src.ID == p.ID }) {
					t.Fatal("migrated Link did not preserve the declaration order, types or target-local property IDs")
				}
				seen[p.ID] = true
			}
			insert := func(d c.Definition, name string) string {
				var row c.Instance
				admin.request("POST", dataURL+"/data/schemas/"+d.ID+"/instances", c.WriteRequest{
					IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{d.Schema.Properties[0].ID: raw(name)},
				}, nil, 201, &row)
				return row.ID
			}
			a, b := insert(left, "甲架"), insert(left, "乙架")
			x, y := insert(right, "上册"), insert(right, "下册")
			url := dataURL + "/data/links/" + relation.ID + "/instances"
			request := c.LinkWriteRequest{SourceID: a, TargetID: x}
			if len(properties) > 0 {
				request.Values = ontologyEdgeValues(link.Properties)
			}
			admin.request("POST", url, request, nil, 201, nil)
			if len(properties) > 0 {
				readOntologyPropertyEdge(t, graphSite{admin: admin, data: data}, relation.ID, a, x, "", link.Properties)
			}
			admin.request("POST", url, c.LinkWriteRequest{SourceID: a, TargetID: y}, nil, 201, nil)
			admin.request("POST", url, c.LinkWriteRequest{SourceID: b, TargetID: x}, nil, 409, nil)
			var edges struct{ Data []c.LinkInstance }
			admin.request("GET", url+"?direction=in&instanceId="+x+"&limit=10", nil, nil, 200, &edges)
			if len(edges.Data) != 1 || edges.Data[0].LinkID != relation.ID ||
				edges.Data[0].SourceID != a || edges.Data[0].TargetID != x {
				t.Fatal("migrated 1:N Link did not enforce target uniqueness or return the expected edge")
			}
		}
	}
}
