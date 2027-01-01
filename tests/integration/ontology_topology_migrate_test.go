package integration_test

import (
	"encoding/json"
	"reflect"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func topologyMigrationFixture(admin *publicSecurityHTTP, dataURL string, spec topologyRelation) migrationFixture {
	return func(source, sourceGroup, target, originalGroup string,
		publish func(c.Definition) c.CurrentDefinition) (c.CurrentDefinition, migrationCheck) {
		model := func(category, group, name string) c.CurrentDefinition {
			return publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: name,
				Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
					Properties: []c.Property{{ID: c.NewID(), Name: "名称", DataType: "string", Nullable: true}}}})
		}
		nodes := model(source, sourceGroup, "节点")
		link := spec.definition(nodes.Definition.ID)
		if spec.kind == "dag" {
			link.ContextSchemaID = model(source, sourceGroup, "项目").Definition.ID
			link.Properties = ontologyEdgeProperties()
		}
		original := publish(c.Definition{CategoryID: source, GroupID: sourceGroup, Kind: c.KindLink, Name: spec.name, Link: link})
		existing := model(target, originalGroup, "节点")
		return existing, func(t *testing.T, current map[string]c.CurrentDefinition, newGroup string) {
			node, relation := current["节点"].Definition, current[spec.name].Definition
			got := relation.Link
			if node.ID != existing.Definition.ID || node.ID == nodes.Definition.ID || current["节点"].ETag != existing.ETag ||
				relation.ID == original.Definition.ID || relation.GroupID != newGroup || got == nil ||
				got.Topology != spec.kind || got.Cardinality != spec.cardinality || got.SourceSchemaID != node.ID ||
				got.TargetSchemaID != node.ID || got.OnDelete != "restrict" || got.StorageBinding == nil ||
				got.StorageBinding.Mode != "managed" || len(got.Properties) != len(link.Properties) {
				t.Fatal("migrated topology or target endpoints differ from plan")
			}
			insert := func(d c.Definition, label string) string {
				var row c.Instance
				admin.request("POST", dataURL+"/data/schemas/"+d.ID+"/instances", c.WriteRequest{
					IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{d.Schema.Properties[0].ID: raw(label)}},
					nil, 201, &row)
				return row.ID
			}
			a, b, z := insert(node, "甲"), insert(node, "乙"), insert(node, "丙")
			url := dataURL + "/data/links/" + relation.ID + "/instances"
			add := func(scope, from, to string, status int) {
				t.Helper()
				request := c.LinkWriteRequest{ContextID: scope, SourceID: from, TargetID: to}
				if len(got.Properties) > 0 {
					request.Values = ontologyEdgeValues(got.Properties)
				}
				if status == 409 {
					var problem c.Error
					admin.request("POST", url, request, nil, status, &problem)
					if problem.Code != "link_topology_conflict" {
						t.Fatal("expected topology conflict")
					}
					return
				}
				admin.request("POST", url, request, nil, status, nil)
			}
			if spec.kind == "tree" {
				if got.ContextSchemaID != "" {
					t.Fatal("unexpected tree scope")
				}
				add("", a, b, 201)
				add("", z, b, 409)
				add("", b, z, 201)
				add("", z, a, 409)
				return
			}
			project := current["项目"].Definition
			if project.ID == "" || project.ID == link.ContextSchemaID || project.GroupID != newGroup ||
				got.ContextSchemaID != project.ID {
				t.Fatal("DAG did not bind the newly created context schema")
			}
			east, west := insert(project, "东"), insert(project, "西")
			add(east, a, b, 201)
			add(east, b, z, 201)
			add(east, z, a, 409)
			add(west, z, a, 201)
			add(west, a, z, 409)
			for scope, count := range map[string]int{east: 0, west: 1} {
				var page struct{ Data []c.LinkInstance }
				admin.request("GET", url+"?direction=out&instanceId="+z+"&contextId="+scope+"&limit=10", nil, nil, 200, &page)
				if len(page.Data) != count || count == 1 && (page.Data[0].ContextID != scope || page.Data[0].TargetID != a ||
					!reflect.DeepEqual(page.Data[0].Values, ontologyEdgeValues(got.Properties))) {
					t.Fatal("DAG returned another scope or lost relationship properties")
				}
			}
		}
	}
}
