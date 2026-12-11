package integration_test

import (
	"encoding/json"
	"fmt"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyCallableFieldMigration(t *testing.T, admin, other *executionHTTP, meta, data, execution string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	old, next, spare := c.NewID(), c.NewID(), c.NewID()
	property := func(id, name string) c.Property {
		return c.Property{ID: id, Name: name, DataType: "string", Nullable: true}
	}
	model := publish(c.Definition{Name: "调用字段演进", Kind: c.KindSchema, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{property(old, "原值"), property(next, "新值"), property(spare, "旁列")}}})
	schema := model.Definition.ID
	def := meta + "/metadata/definitions/"
	match := func(tag string) map[string]string { return map[string]string{"If-Match": `"` + tag + `"`} }
	draft := func(record c.CurrentDefinition) map[string]string {
		h := admin.request("PUT", def+record.Definition.ID+"/draft", record.Definition, match(record.ETag), 200, nil)
		return map[string]string{"If-Match": h.Get("ETag")}
	}
	republish := func(record c.CurrentDefinition) c.CurrentDefinition {
		admin.request("POST", def+record.Definition.ID+"/publish", nil, draft(record), 200, nil)
		var live c.CurrentDefinition
		admin.request("GET", def+record.Definition.ID, nil, nil, 200, &live)
		return live
	}
	grant := func(bindings map[string]string) []c.DataWriteCapability {
		return []c.DataWriteCapability{{SchemaID: schema, Operations: []string{"create"}, FieldBindings: bindings}}
	}
	writer := func(name string, bindings map[string]string) c.CurrentDefinition {
		return publish(c.Definition{Name: name, Kind: c.KindFunction, Function: &c.Callable{
			SideEffects: "dataWrite", DataWrite: grant(bindings), Input: []c.Property{{Name: "旁列", DataType: "boolean", Required: true}}, Output: []c.Property{{Name: "完成", DataType: "boolean"}},
			Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 10, Source: fmt.Sprintf("def main(inputs,ctx):\n    field = %q if inputs['旁列'] else %q\n    ctx.data.create(%q,{field:'sample'},'r')\n    return {'完成':True}\n", spare, old, schema)},
		}})
	}
	original := writer("旧写函数", nil)
	bound := publish(c.Definition{Name: "调用写入", Kind: c.KindAction, Action: &c.Callable{FunctionID: original.Definition.ID, SideEffects: "dataWrite", DataWrite: grant(nil), Input: []c.Property{{Name: "旁列", DataType: "boolean", Required: true}}, Output: []c.Property{{Name: "完成", DataType: "boolean"}}}})
	run := func(record c.CurrentDefinition, otherField bool) c.Invocation {
		call := record.Definition.Action
		if call == nil {
			call = record.Definition.Function
		}
		intent := c.InvocationRequest{DefinitionID: record.Definition.ID, Input: map[string]json.RawMessage{call.Input[0].ID: raw(otherField)}}
		var result c.Invocation
		admin.request("POST", execution+"/execution/invocations", intent, map[string]string{"Idempotency-Key": c.NewID()}, 201, &result)
		return result
	}
	if result := run(bound, false); result.Transaction == nil || !result.Transaction.Committed {
		t.Fatal("legacy writer failed", result.Error)
	}
	readSource := func(id string) string {
		return fmt.Sprintf("def main(inputs):\n    return {'值':inputs['当前记录'][%q]}\n", id)
	}
	readAction := publish(c.Definition{Name: "迁移记录读取", Kind: c.KindAction, Action: &c.Callable{SideEffects: "none", TargetSchemaIDs: []string{schema},
		RecordRead: &c.ActionRecordRead{SchemaID: schema, InstanceInputID: "anchor", FieldIDs: []string{old}},
		Input:      []c.Property{{ID: "anchor", Name: "实例", DataType: "uuid", Required: true}}, Output: []c.Property{{Name: "值", DataType: "string", Nullable: true}},
		Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 10, Source: readSource(old)},
	}})
	model.Definition.Schema.Properties[0].Deprecated = true
	retire := draft(model)
	check := func(want bool) {
		var preview c.PrepareResult
		admin.request("POST", def+schema+"/preview", nil, retire, 200, &preview)
		blocked := false
		for _, field := range preview.FieldRetirement {
			if field.FieldID == old {
				blocked = field.CallableWrite
			}
		}
		if blocked != want {
			t.Fatalf("callable blocker %v, expected %v", blocked, want)
		}
	}
	check(true)
	// A replacement Function lets each Action publish its matching binding
	// independently. Old callers keep working until their own publication.
	replacement := writer("替代写函数", map[string]string{old: next})
	bound.Definition.Action.FunctionID = replacement.Definition.ID
	bound.Definition.Action.DataWrite = grant(map[string]string{old: next})
	bound = republish(bound)
	original.Definition.Function.DataWrite = grant(map[string]string{old: next})
	update := draft(original)
	check(true)
	admin.request("POST", def+schema+"/publish", nil, retire, 422, nil)
	admin.request("POST", def+original.Definition.ID+"/publish", nil, update, 200, nil)
	check(false)
	var readPreview c.PrepareResult
	admin.request("POST", def+schema+"/preview", nil, retire, 200, &readPreview)
	if len(readPreview.FieldRetirement) == 0 || !readPreview.FieldRetirement[0].ActionRecordRead {
		t.Fatal("missing independent read dependency")
	}
	readAction.Definition.Action.RecordRead.FieldIDs = []string{next}
	readAction.Definition.Action.Runtime.Source = readSource(next)
	readAction = republish(readAction)
	// An unpublished draft alone must block the Schema change even though
	// the current callable already points at the replacement field.
	replacement.Definition.Function.DataWrite = grant(map[string]string{old: old})
	restoreOld := draft(replacement)
	check(true)
	admin.request("POST", def+schema+"/publish", nil, retire, 422, nil)
	admin.request("DELETE", def+replacement.Definition.ID+"/draft", nil, restoreOld, 204, nil)
	check(false)
	admin.request("POST", def+schema+"/publish", nil, retire, 200, nil)
	admin.request("GET", def+schema, nil, nil, 200, &model)
	model.Definition.Schema.Properties = model.Definition.Schema.Properties[1:]
	model.Definition.Schema.DroppedFieldIDs = []string{old}
	model = republish(model)
	if len(model.Definition.Schema.DroppedFieldIDs) != 1 || model.Definition.Schema.DroppedFieldIDs[0] != old {
		t.Fatal("retired source field not physically removed")
	}
	result := run(bound, false)
	if result.Transaction == nil || !result.Transaction.Committed {
		t.Fatal("migrated writer failed", result.Error)
	}
	other.request("GET", execution+"/execution/invocations/"+result.ID, nil, nil, 404, nil)
	if denied := run(bound, true); denied.Status != "failed" || denied.Error == nil || denied.Error.Code != "data_scope_denied" {
		t.Fatalf("undeclared write was not rejected: %s %+v", denied.Status, denied.Error)
	}
	var rows c.QueryResult
	admin.request("POST", data+"/data/query", c.QuerySpec{From: c.Source{SchemaID: schema}, Select: []string{next, spare}, Page: c.Page{Limit: 10}}, nil, 200, &rows)
	written := 0
	for _, row := range rows.Data {
		if string(row.Values[next]) == `"sample"` {
			written++
			var readResult c.Invocation
			admin.request("POST", execution+"/execution/invocations", c.InvocationRequest{DefinitionID: readAction.Definition.ID, Input: map[string]json.RawMessage{"anchor": raw(row.ID)}}, map[string]string{"Idempotency-Key": c.NewID()}, 201, &readResult)
			if string(readResult.Output[readAction.Definition.Action.Output[0].ID]) != `"sample"` {
				t.Fatal("migrated read declaration did not return new field", readResult.Error)
			}
		}
	}
	if len(rows.Data) != 2 || written != 1 {
		t.Fatal("unexpected physical rows after field migration")
	}
}
