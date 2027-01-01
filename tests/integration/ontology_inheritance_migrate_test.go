package integration_test

import (
	"encoding/json"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func inheritanceMigrationFixture(admin *publicSecurityHTTP, dataURL string) migrationFixture {
	return func(source, sourceGroup, target, originalGroup string,
		publish func(c.Definition) c.CurrentDefinition) (c.CurrentDefinition, migrationCheck) {
		create := func(category, group, name, parent, field string) c.CurrentDefinition {
			model := &c.Schema{Mode: "schema_2_db", StorageLayout: "single"}
			if parent != "" {
				model.BaseSchemaRef = &c.SchemaReference{ID: parent}
			}
			if field != "" {
				model.Properties = []c.Property{{ID: c.NewID(), Name: field, DataType: "string", Nullable: true}}
			}
			return publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: name, Schema: model})
		}
		base := create(source, sourceGroup, "资料", "", "标题")
		create(source, sourceGroup, "笔记", base.Definition.ID, "内容")
		root := create(source, sourceGroup, "馆藏", "", "名称")
		middle := create(source, sourceGroup, "图书", root.Definition.ID, "作者")
		create(source, sourceGroup, "电子书", middle.Definition.ID, "")
		existing := create(target, originalGroup, "资料", "", "标题")
		// Source and target have unrelated stable identities despite identical business names.
		return existing, func(t *testing.T, current map[string]c.CurrentDefinition, newGroup string) {
			reused := current["资料"]
			if reused.ETag != existing.ETag || reused.Definition.ID != existing.Definition.ID ||
				reused.Definition.ID == base.Definition.ID || reused.Definition.GroupID != originalGroup {
				t.Fatal("existing parent was replaced or rewritten")
			}
			for _, pair := range [][2]string{{"资料", "笔记"}, {"馆藏", "图书"}, {"图书", "电子书"}} {
				parent, child := current[pair[0]].Definition, current[pair[1]].Definition
				if parent.Schema == nil || child.Schema == nil || child.GroupID != newGroup ||
					child.Schema.BaseSchemaRef == nil || child.Schema.BaseSchemaRef.ID != parent.ID ||
					!slices.Contains(child.Schema.AncestorIDs, parent.ID) {
					t.Fatal("child does not reference the target parent")
				}
				for _, field := range parent.Schema.Properties {
					origin := field.InheritedFrom
					if origin == "" {
						origin = parent.ID
					}
					got, ok := findInheritedField(child.Schema.Properties, field.ID)
					if !ok || got.Name != field.Name || got.InheritedFrom != origin {
						t.Fatal("child lost inherited field identity or declaration owner")
					}
				}
			}
			if current["馆藏"].Definition.ID == root.Definition.ID || current["图书"].Definition.ID == middle.Definition.ID ||
				!slices.Contains(current["电子书"].Definition.Schema.AncestorIDs, current["馆藏"].Definition.ID) {
				t.Fatal("new family did not resolve target-local ancestors")
			}
			for _, name := range []string{"笔记", "电子书"} {
				child := current[name].Definition
				if len(child.Schema.Properties) != 2 {
					t.Fatal("unexpected effective field count")
				}
				left, right := child.Schema.Properties[0].ID, child.Schema.Properties[1].ID
				url := dataURL + "/data/schemas/" + child.ID + "/instances"
				var created, row c.Instance
				admin.request("POST", url, c.WriteRequest{IdempotencyKey: c.NewID(),
					Values: map[string]json.RawMessage{left: raw("甲"), right: raw("乙")}}, nil, 201, &created)
				admin.request("GET", url+"/"+created.ID, nil, nil, 200, &row)
				if row.SchemaID != child.ID || string(row.Values[left]) != `"甲"` || string(row.Values[right]) != `"乙"` {
					t.Fatal("migrated inherited fields did not round trip")
				}
			}
		}
	}
}
