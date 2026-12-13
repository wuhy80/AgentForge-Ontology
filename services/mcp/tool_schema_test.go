package gateway

import (
	"encoding/json"
	"testing"
)

func TestObjectToolSchemaUsesJSONSchemaContainers(t *testing.T) {
	for _, schema := range []map[string]any{
		objectSchema(nil),
		objectSchema(map[string]any{"limit": integerProperty("limit")}),
		objectSchema(map[string]any{"id": stringProperty("id")}, "id"),
	} {
		raw, err := json.Marshal(schema)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if json.Unmarshal(raw, &decoded) != nil {
			t.Fatal("invalid tool schema JSON")
		}
		if _, ok := decoded["properties"].(map[string]any); !ok {
			t.Fatal("properties must encode as object, never null")
		}
		if _, ok := decoded["required"].([]any); !ok {
			t.Fatal("required must encode as array, never null")
		}
	}
}
