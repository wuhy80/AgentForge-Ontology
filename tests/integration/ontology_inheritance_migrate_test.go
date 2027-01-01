package integration_test

import (
	"encoding/json"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func inheritedAppendFixture(admin *publicSecurityHTTP, dataURL string, appendToParent bool) migrationFixture {
	return func(source, sourceGroup, target, originalGroup string,
		publish func(c.Definition) c.CurrentDefinition) (c.CurrentDefinition, migrationCheck) {
		field := func(name string) c.Property {
			return c.Property{ID: c.NewID(), Name: name, DataType: "string", Nullable: true}
		}
		family := func(category, group string, baseFields, fields []c.Property) (c.CurrentDefinition, c.CurrentDefinition) {
			parent := publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: "资料",
				Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: baseFields}})
			child := publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: "笔记",
				Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: fields,
					BaseSchemaRef: &c.SchemaReference{ID: parent.Definition.ID}}})
			return parent, child
		}
		comment, body := field("备注"), field("内容")
		baseFields, fields := []c.Property{field("标题")}, []c.Property{field("内容")}
		if appendToParent {
			baseFields = append(baseFields, comment)
		} else {
			fields = append(fields, comment)
		}
		family(source, sourceGroup, baseFields, fields)
		parent, leaf := family(target, originalGroup, []c.Property{field("标题")}, []c.Property{body})
		title := parent.Definition.Schema.Properties[0].ID
		url := dataURL + "/data/schemas/" + leaf.Definition.ID + "/instances"
		var original c.Instance
		admin.request("POST", url, c.WriteRequest{IdempotencyKey: c.NewID(),
			Values: map[string]json.RawMessage{title: raw("甲"), body.ID: raw("乙")}}, nil, 201, &original)
		existing := leaf
		var parentRow c.Instance
		parentURL := dataURL + "/data/schemas/" + parent.Definition.ID + "/instances"
		if appendToParent {
			existing = parent
			admin.request("POST", parentURL, c.WriteRequest{IdempotencyKey: c.NewID(),
				Values: map[string]json.RawMessage{title: raw("丁")}}, nil, 201, &parentRow)
		}
		return existing, func(t *testing.T, current map[string]c.CurrentDefinition, _ string) {
			updated := current["笔记"].Definition
			base := current["资料"]
			if (base.ETag != parent.ETag) != appendToParent || base.Definition.ID != parent.Definition.ID ||
				base.Definition.GroupID != originalGroup || current["笔记"].ETag == leaf.ETag ||
				updated.ID != leaf.Definition.ID || updated.GroupID != originalGroup || updated.Schema == nil ||
				updated.Schema.BaseSchemaRef == nil || updated.Schema.BaseSchemaRef.ID != parent.Definition.ID ||
				!slices.Equal(updated.Schema.AncestorIDs, leaf.Definition.Schema.AncestorIDs) || len(updated.Schema.Properties) != 3 {
				t.Fatal("unexpected inheritance revision, model identity, group or ancestor chain")
			}
			fields := updated.Schema.Properties
			inherited, inheritedOK := findInheritedField(fields, title)
			local, localOK := findInheritedField(fields, body.ID)
			i := slices.IndexFunc(fields, func(p c.Property) bool { return p.Name == comment.Name })
			if !inheritedOK || inherited.InheritedFrom != parent.Definition.ID || inherited.Name != "标题" ||
				!localOK || local.InheritedFrom != "" || local.Name != body.Name || i < 0 ||
				fields[i].ID == "" || fields[i].ID == comment.ID || !fields[i].Nullable {
				t.Fatal("existing declarations changed or the new field was not bound")
			}
			added := fields[i].ID
			if appendToParent {
				if base.Definition.Schema == nil || len(base.Definition.Schema.Properties) != 2 || fields[i].InheritedFrom != base.Definition.ID {
					t.Fatal("missing parent declaration or inherited origin")
				}
				declared, ok := findInheritedField(base.Definition.Schema.Properties, added)
				if !ok || declared.Name != comment.Name || declared.InheritedFrom != "" || !declared.Nullable {
					t.Fatal("new inherited field is not bound to the parent declaration")
				}
				var row c.Instance
				admin.request("GET", parentURL+"/"+parentRow.ID, nil, nil, 200, &row)
				if string(row.Values[title]) != `"丁"` || string(row.Values[added]) != "null" {
					t.Fatal("parent data changed during family append")
				}
			} else if fields[i].InheritedFrom != "" {
				t.Fatal("new leaf field must be a local declaration")
			}
			path := url + "/" + original.ID
			var row, reread c.Instance
			admin.request("GET", path, nil, nil, 200, &row)
			if string(row.Values[title]) != `"甲"` || string(row.Values[body.ID]) != `"乙"` || string(row.Values[added]) != "null" {
				t.Fatal("leaf append lost existing values or failed to initialize the added field to null")
			}
			admin.request("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{added: raw("丙")}},
				map[string]string{"If-Match": `"` + row.ETag + `"`}, 200, nil)
			admin.request("GET", path, nil, nil, 200, &reread)
			if string(reread.Values[title]) != `"甲"` || string(reread.Values[body.ID]) != `"乙"` || string(reread.Values[added]) != `"丙"` {
				t.Fatal("leaf field update failed to preserve inherited and local values")
			}
		}
	}
}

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
