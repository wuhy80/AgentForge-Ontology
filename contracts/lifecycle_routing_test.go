package contracts

import (
	"encoding/json"
	"testing"
)

func TestRoutingConditionsPreserveTypesAndRejectUnboundInputs(t *testing.T) {
	schema := &Schema{Properties: []Property{{ID: "amount", DataType: "decimal", Precision: 21, Scale: 3}, {ID: "flag", DataType: "boolean"}, {ID: "text", DataType: "longtext"}, {ID: "choice", DataType: "string", EnumID: "enum", EnumETag: "current", EnumValues: []EnumValue{{Code: "old", Deprecated: true}}}}}
	condition := func(e Expression) *LifecycleRouting { return &LifecycleRouting{Branches: []LifecycleBranch{{When: e}}} }
	for _, e := range []Expression{{Op: "gt", Field: "amount", Value: json.RawMessage(`"9007199254740993.001"`)}, {Op: "in", Field: "flag", Value: json.RawMessage(`[true,false]`)}, {Op: "isNull", Field: "amount"}, {Op: "eq", Field: "choice", Value: json.RawMessage(`"old"`)}} {
		if _, err := LifecycleRoutingFields(schema, condition(e), true); err != nil {
			t.Fatalf("valid expression %s rejected: %v", e.Op, err)
		}
	}
	for _, e := range []Expression{{Op: "gt", Field: "amount", Value: json.RawMessage(`9007199254740993.001`)}, {Op: "eq", Field: "amount", Value: json.RawMessage(`null`)}, {Op: "in", Field: "flag", Value: json.RawMessage(`["true"]`)}, {Op: "eq", Field: "text", Value: json.RawMessage(`"x"`)}, {Op: "eq", Field: "choice", Value: json.RawMessage(`"unknown"`)}, {Op: "isNull", Field: "amount", Parameter: "x"}, {Op: "isNull", Field: "amount", ValueRef: &PermissionValueRef{}}, {Op: "and", Args: []Expression{}}} {
		if _, err := LifecycleRoutingFields(schema, condition(e), true); err == nil {
			t.Fatalf("invalid expression accepted: %+v", e)
		}
	}
}
