package integration_test

import (
	"encoding/json"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func abstractStandaloneFixture(admin *publicSecurityHTTP, dataURL string, leaf bool) migrationFixture {
	return func(source, sourceGroup, target, originalGroup string,
		publish func(c.Definition) c.CurrentDefinition) (c.CurrentDefinition, migrationCheck) {
		field := func(name string) c.Property {
			return c.Property{ID: c.NewID(), Name: name, DataType: "string", Nullable: true}
		}
		added := field("说明")
		create := func(category, group string) (c.CurrentDefinition, c.CurrentDefinition) {
			var parent c.CurrentDefinition
			model := &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Abstract: true}
			if leaf {
				parent = publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: "资料",
					Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{field("标题")}}})
				model.BaseSchemaRef = &c.SchemaReference{ID: parent.Definition.ID}
				model.Properties = append(model.Properties, field("编号"))
			}
			if category == source {
				model.Properties = append(model.Properties, added)
			}
			return parent, publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: "抽象档案", Schema: model})
		}
		create(source, sourceGroup)
		parent, existing := create(target, originalGroup)
		return existing, func(t *testing.T, current map[string]c.CurrentDefinition, _ string) {
			updated := current["抽象档案"]
			model, old := updated.Definition.Schema, existing.Definition.Schema
			if updated.ETag == existing.ETag || updated.Definition.ID != existing.Definition.ID ||
				updated.Definition.GroupID != originalGroup || model == nil || !model.Abstract ||
				!slices.Equal(model.AncestorIDs, old.AncestorIDs) || len(model.Properties) != len(old.Properties)+1 {
				t.Fatal("standalone append changed the abstract model identity, group or ancestry")
			}
			if leaf {
				if current["资料"].ETag != parent.ETag || model.BaseSchemaRef == nil || model.BaseSchemaRef.ID != parent.Definition.ID {
					t.Fatal("abstract leaf append changed parent or binding")
				}
			} else if model.BaseSchemaRef != nil || len(old.Properties) != 0 {
				t.Fatal("expected an initially empty abstract root")
			}
			for i, prop := range old.Properties {
				if model.Properties[i].ID != prop.ID || model.Properties[i].InheritedFrom != prop.InheritedFrom {
					t.Fatal("abstract leaf append lost an existing field or its declaration origin")
				}
			}
			prop := model.Properties[len(old.Properties)]
			if prop.Name != added.Name || prop.ID == "" || prop.ID == added.ID || prop.InheritedFrom != "" || !prop.Nullable {
				t.Fatal("new abstract field must be local, nullable and target-bound")
			}
			var rejected c.Error
			admin.request("POST", dataURL+"/data/schemas/"+updated.Definition.ID+"/instances",
				c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{prop.ID: raw("甲")}}, nil, 422, &rejected)
			if rejected.Code != "abstract_schema" {
				t.Fatal("abstract model must still reject direct instance creation")
			}
		}
	}
}

type inheritedAppendCase struct {
	name                                  string
	leaf, middle, enum, newEnum, abstract bool
}

func inheritedAppendFixture(admin *publicSecurityHTTP, dataURL string, tc inheritedAppendCase) migrationFixture {
	return func(source, sourceGroup, target, originalGroup string,
		publish func(c.Definition) c.CurrentDefinition) (c.CurrentDefinition, migrationCheck) {
		field := func(name string) c.Property {
			return c.Property{ID: c.NewID(), Name: name, DataType: "string", Nullable: true}
		}
		appendToParent := !tc.leaf
		var ancestor, targetEnum c.CurrentDefinition
		family := func(category, group string, baseFields, fields []c.Property) (c.CurrentDefinition, c.CurrentDefinition) {
			model := &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: baseFields, Abstract: tc.abstract}
			if tc.middle {
				root := publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: "馆藏",
					Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{field("编号")}}})
				model.BaseSchemaRef = &c.SchemaReference{ID: root.Definition.ID}
				if category == target {
					ancestor = root
				}
			}
			parent := publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: "资料",
				Schema: model})
			child := publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: "笔记",
				Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: fields,
					BaseSchemaRef: &c.SchemaReference{ID: parent.Definition.ID}}})
			return parent, child
		}
		comment, body := field("备注"), field("内容")
		if tc.enum {
			createEnum := func(category, group string) c.CurrentDefinition {
				return publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindEnum, Name: "资料状态",
					Enum: &c.Enum{Values: []c.EnumValue{{Code: "ok", Label: "有效"}}}})
			}
			comment.Name = "状态"
			comment.EnumID = createEnum(source, sourceGroup).Definition.ID
			if !tc.newEnum {
				targetEnum = createEnum(target, originalGroup)
			}
		}
		baseFields, fields := []c.Property{field("标题")}, []c.Property{field("内容")}
		if appendToParent {
			baseFields = append(baseFields, comment)
		} else {
			fields = append(fields, comment)
		}
		family(source, sourceGroup, baseFields, fields)
		titleField := field("标题")
		parent, leaf := family(target, originalGroup, []c.Property{titleField}, []c.Property{body})
		title := titleField.ID
		url := dataURL + "/data/schemas/" + leaf.Definition.ID + "/instances"
		var original c.Instance
		admin.request("POST", url, c.WriteRequest{IdempotencyKey: c.NewID(),
			Values: map[string]json.RawMessage{title: raw("甲"), body.ID: raw("乙")}}, nil, 201, &original)
		existing := leaf
		var parentRow c.Instance
		parentURL := dataURL + "/data/schemas/" + parent.Definition.ID + "/instances"
		if appendToParent {
			existing = parent
			if !tc.abstract {
				admin.request("POST", parentURL, c.WriteRequest{IdempotencyKey: c.NewID(),
					Values: map[string]json.RawMessage{title: raw("丁")}}, nil, 201, &parentRow)
			}
		}
		return existing, func(t *testing.T, current map[string]c.CurrentDefinition, _ string) {
			updated := current["笔记"].Definition
			base := current["资料"]
			if (base.ETag != parent.ETag) != appendToParent || base.Definition.ID != parent.Definition.ID ||
				base.Definition.GroupID != originalGroup || current["笔记"].ETag == leaf.ETag ||
				updated.ID != leaf.Definition.ID || updated.GroupID != originalGroup || updated.Schema == nil || updated.Schema.Abstract ||
				updated.Schema.BaseSchemaRef == nil || updated.Schema.BaseSchemaRef.ID != parent.Definition.ID ||
				!slices.Equal(updated.Schema.AncestorIDs, leaf.Definition.Schema.AncestorIDs) || len(updated.Schema.Properties) != len(leaf.Definition.Schema.Properties)+1 {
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
				if base.Definition.Schema == nil || len(base.Definition.Schema.Properties) != len(parent.Definition.Schema.Properties)+1 || fields[i].InheritedFrom != base.Definition.ID {
					t.Fatal("missing parent declaration or inherited origin")
				}
				declared, ok := findInheritedField(base.Definition.Schema.Properties, added)
				if !ok || declared.Name != comment.Name || declared.InheritedFrom != "" || !declared.Nullable {
					t.Fatal("new inherited field is not bound to the parent declaration")
				}
				if tc.middle {
					root := current["馆藏"]
					if root.ETag != ancestor.ETag || root.Definition.ID != ancestor.Definition.ID ||
						!slices.Equal(base.Definition.Schema.AncestorIDs, []string{ancestor.Definition.ID}) {
						t.Fatal("middle append changed its external ancestor")
					}
					for _, model := range []*c.Schema{base.Definition.Schema, updated.Schema} {
						id, found := findInheritedField(model.Properties, ancestor.Definition.Schema.Properties[0].ID)
						if !found || id.InheritedFrom != ancestor.Definition.ID {
							t.Fatal("middle append lost grandparent field identity")
						}
					}
				}
				if tc.enum {
					state := current["资料状态"]
					if (!tc.newEnum && (state.ETag != targetEnum.ETag || state.Definition.ID != targetEnum.Definition.ID)) ||
						state.Definition.ID == "" ||
						state.Definition.ID == comment.EnumID || declared.EnumID != state.Definition.ID || fields[i].EnumID != state.Definition.ID {
						t.Fatal("family append did not preserve the destination enum binding")
					}
					admin.request("POST", url, c.WriteRequest{IdempotencyKey: c.NewID(),
						Values: map[string]json.RawMessage{added: raw("unknown")}}, nil, 422, nil)
				}
				if base.Definition.Schema.Abstract != tc.abstract {
					t.Fatal("append changed the parent abstract flag")
				}
				if tc.abstract {
					var rejected c.Error
					admin.request("POST", parentURL, c.WriteRequest{IdempotencyKey: c.NewID(),
						Values: map[string]json.RawMessage{title: raw("丁")}}, nil, 422, &rejected)
					if rejected.Code != "abstract_schema" {
						t.Fatal("abstract parent must reject direct instance creation")
					}
				} else {
					var row c.Instance
					admin.request("GET", parentURL+"/"+parentRow.ID, nil, nil, 200, &row)
					if string(row.Values[title]) != `"丁"` || string(row.Values[added]) != "null" {
						t.Fatal("parent data changed during family append")
					}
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
			value := "丙"
			if tc.enum {
				value = "ok"
			}
			admin.request("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{added: raw(value)}},
				map[string]string{"If-Match": `"` + row.ETag + `"`}, 200, nil)
			admin.request("GET", path, nil, nil, 200, &reread)
			if string(reread.Values[title]) != `"甲"` || string(reread.Values[body.ID]) != `"乙"` || string(reread.Values[added]) != string(raw(value)) {
				t.Fatal("leaf field update failed to preserve inherited and local values")
			}
		}
	}
}

func inheritanceMigrationFixture(admin *publicSecurityHTTP, dataURL string, abstract bool) migrationFixture {
	return func(source, sourceGroup, target, originalGroup string,
		publish func(c.Definition) c.CurrentDefinition) (c.CurrentDefinition, migrationCheck) {
		create := func(category, group, name, parent, field string, isAbstract bool) c.CurrentDefinition {
			model := &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Abstract: isAbstract}
			if parent != "" {
				model.BaseSchemaRef = &c.SchemaReference{ID: parent}
			}
			if field != "" {
				model.Properties = []c.Property{{ID: c.NewID(), Name: field, DataType: "string", Nullable: true}}
			}
			return publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: name, Schema: model})
		}
		base := create(source, sourceGroup, "资料", "", "标题", abstract)
		create(source, sourceGroup, "笔记", base.Definition.ID, "内容", false)
		root := create(source, sourceGroup, "馆藏", "", "名称", abstract)
		middle := create(source, sourceGroup, "图书", root.Definition.ID, "作者", abstract)
		create(source, sourceGroup, "电子书", middle.Definition.ID, "", false)
		existing := create(target, originalGroup, "资料", "", "标题", abstract)
		// Source and target have unrelated stable identities despite identical business names.
		return existing, func(t *testing.T, current map[string]c.CurrentDefinition, newGroup string) {
			reused := current["资料"]
			if reused.ETag != existing.ETag || reused.Definition.ID != existing.Definition.ID ||
				reused.Definition.ID == base.Definition.ID || reused.Definition.GroupID != originalGroup {
				t.Fatal("existing parent was replaced or rewritten")
			}
			for _, pair := range [][2]string{{"资料", "笔记"}, {"馆藏", "图书"}, {"图书", "电子书"}} {
				parent, child := current[pair[0]].Definition, current[pair[1]].Definition
				if parent.Schema == nil || parent.Schema.Abstract != abstract || child.Schema == nil || child.GroupID != newGroup ||
					child.Schema.BaseSchemaRef == nil || child.Schema.BaseSchemaRef.ID != parent.ID ||
					!slices.Contains(child.Schema.AncestorIDs, parent.ID) {
					t.Fatal("child does not reference the target parent")
				}
				if abstract {
					var rejected c.Error
					admin.request("POST", dataURL+"/data/schemas/"+parent.ID+"/instances",
						c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{
							parent.Schema.Properties[0].ID: raw("甲"),
						}}, nil, 422, &rejected)
					if rejected.Code != "abstract_schema" {
						t.Fatal("migrated abstract parent must reject direct instance creation")
					}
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
				if child.Schema.Abstract || len(child.Schema.Properties) != 2 {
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
