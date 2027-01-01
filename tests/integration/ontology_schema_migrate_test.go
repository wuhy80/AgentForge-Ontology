package integration_test

import (
	"encoding/json"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func schemaMigrationFixture(admin *publicSecurityHTTP, dataURL string) migrationFixture {
	return func(source, sourceGroup, target, originalGroup string,
		publish func(c.Definition) c.CurrentDefinition) (c.CurrentDefinition, migrationCheck) {
		create := func(category, group, name string, fields ...string) c.CurrentDefinition {
			model := &c.Schema{Mode: "schema_2_db", StorageLayout: "single"}
			for _, field := range fields {
				model.Properties = append(model.Properties, c.Property{ID: c.NewID(), Name: field, DataType: "string", Nullable: true})
			}
			return publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: name, Schema: model})
		}
		create(source, sourceGroup, "图书", "书名", "备注")
		create(source, sourceGroup, "作者", "姓名")
		existing := create(target, originalGroup, "图书", "书名")
		title := existing.Definition.Schema.Properties[0].ID
		insert := func(schema, field string) c.Instance {
			var row c.Instance
			admin.request("POST", dataURL+"/data/schemas/"+schema+"/instances", c.WriteRequest{
				IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw("保留值")},
			}, nil, 201, &row)
			return row
		}
		original := insert(existing.Definition.ID, title)
		return existing, func(t *testing.T, current map[string]c.CurrentDefinition, newGroup string) {
			added, updated := current["作者"].Definition, current["图书"].Definition
			if added.ID == "" || added.GroupID != newGroup || added.Schema == nil || len(added.Schema.Properties) != 1 ||
				added.Schema.Properties[0].Name != "姓名" || updated.ID != existing.Definition.ID || updated.GroupID != originalGroup ||
				updated.Schema == nil || len(updated.Schema.Properties) != 2 || updated.Schema.Properties[0].ID != title {
				t.Fatal("schema migration did not preserve model and field identities or group assignment")
			}
			note := updated.Schema.Properties[1]
			if note.Name != "备注" || note.ID == "" || !note.Nullable || note.Required || note.DataType != "string" || len(note.Default) != 0 {
				t.Fatal("appended field is not a nullable string without a default")
			}
			insert(added.ID, added.Schema.Properties[0].ID)
			path := dataURL + "/data/schemas/" + updated.ID + "/instances/" + original.ID
			var row c.Instance
			admin.request("GET", path, nil, nil, 200, &row)
			if row.ID != original.ID || string(row.Values[title]) != `"保留值"` || string(row.Values[note.ID]) != "null" {
				t.Fatal("existing row was not preserved with a null in the appended field")
			}
			admin.request("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{note.ID: raw("新增值")}},
				map[string]string{"If-Match": `"` + row.ETag + `"`}, 200, nil)
			var reread c.Instance
			admin.request("GET", path, nil, nil, 200, &reread)
			if string(reread.Values[title]) != `"保留值"` || string(reread.Values[note.ID]) != `"新增值"` {
				t.Fatal("appended field write or existing value readback failed")
			}
		}
	}
}
