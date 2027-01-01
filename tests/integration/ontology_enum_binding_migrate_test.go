package integration_test

import (
	"encoding/json"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func enumBindingMigrationFixture(admin *publicSecurityHTTP, dataURL string) migrationFixture {
	return func(source, sourceGroup, target, originalGroup string,
		publish func(c.Definition) c.CurrentDefinition) (c.CurrentDefinition, migrationCheck) {
		createEnum := func(category, group, name string, values ...c.EnumValue) c.CurrentDefinition {
			return publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindEnum, Name: name,
				Enum: &c.Enum{Values: values}})
		}
		createSchema := func(category, group, name string, fields ...c.Property) c.CurrentDefinition {
			return publish(c.Definition{CategoryID: category, GroupID: group, Kind: c.KindSchema, Name: name,
				Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: fields}})
		}
		field := func(name string, enum c.CurrentDefinition) c.Property {
			return c.Property{ID: c.NewID(), Name: name, DataType: "string", Nullable: true, EnumID: enum.Definition.ID}
		}
		ok := c.EnumValue{Code: "ok", Label: "有效"}
		archived := c.EnumValue{Code: "archived", Label: "归档"}
		high := c.EnumValue{Code: "high", Label: "高"}
		state := createEnum(source, sourceGroup, "状态", ok, archived)
		priority := createEnum(source, sourceGroup, "优先级", high)
		createSchema(source, sourceGroup, "任务", field("状态值", state), field("级别", priority))
		createSchema(source, sourceGroup, "计划", field("级别", priority))
		original := createEnum(target, originalGroup, "状态", ok)
		old := field("状态值", original)
		existing := createSchema(target, originalGroup, "任务", old)
		return existing, func(t *testing.T, current map[string]c.CurrentDefinition, newGroup string) {
			stateNow, priorityNow := current["状态"], current["优先级"]
			if stateNow.Definition.ID != original.Definition.ID || stateNow.Definition.ID == state.Definition.ID ||
				stateNow.ETag == original.ETag || stateNow.Definition.Enum == nil ||
				!slices.Equal(stateNow.Definition.Enum.Values, []c.EnumValue{ok, archived}) ||
				priorityNow.Definition.ID == "" || priorityNow.Definition.ID == priority.Definition.ID ||
				priorityNow.Definition.GroupID != newGroup || priorityNow.Definition.Enum == nil ||
				!slices.Equal(priorityNow.Definition.Enum.Values, []c.EnumValue{high}) {
				t.Fatal("expected target-local enums with the reviewed values")
			}
			task, plan := current["任务"].Definition, current["计划"].Definition
			if task.ID != existing.Definition.ID || task.GroupID != originalGroup || task.Schema == nil ||
				len(task.Schema.Properties) != 2 || task.Schema.Properties[0].ID != old.ID ||
				task.Schema.Properties[0].EnumID != original.Definition.ID || task.Schema.Properties[1].EnumID != priorityNow.Definition.ID ||
				plan.GroupID != newGroup || plan.Schema == nil || len(plan.Schema.Properties) != 1 ||
				plan.Schema.Properties[0].EnumID != priorityNow.Definition.ID {
				t.Fatal("expected bindings to the destination enums in existing and new schemas")
			}
			base := dataURL + "/data/schemas/" + task.ID
			var form c.FormDefinition
			admin.request("GET", base+"/form", nil, nil, 200, &form)
			for i, enum := range []c.CurrentDefinition{stateNow, priorityNow} {
				prop := form.Definition.Schema.Properties[i]
				if prop.EnumETag != enum.ETag || !slices.Equal(prop.EnumValues, enum.Definition.Enum.Values) {
					t.Fatal("form did not expose the migrated enum metadata")
				}
			}
			for value, want := range map[string]int{"high": 201, "unknown": 422} {
				admin.request("POST", base+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(),
					Values: map[string]json.RawMessage{old.ID: raw("archived"), task.Schema.Properties[1].ID: raw(value)}}, nil, want, nil)
			}
		}
	}
}
