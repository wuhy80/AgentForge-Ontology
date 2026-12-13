package identity

import (
	"errors"
	"reflect"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestCollectRetiringPolicyFields(t *testing.T) {
	policy := c.PermissionPolicy{Rules: []c.PermissionRule{
		{Operation: "instance.patch", ResourceID: "target", ReadFields: []string{"*", "read"}, WriteFields: []string{"write"},
			RowFilter:    &c.Expression{Op: "and", Args: []c.Expression{{Field: "row"}}},
			NewRowFilter: &c.Expression{Field: "new"}},
		{Operation: "instance.read", ResourceID: "other", ReadFields: []string{"other"},
			RowFilter: &c.Expression{Field: "other", ValueRef: &c.PermissionValueRef{Source: "object", SchemaID: "target", FieldID: "value", MatchFieldID: "match"}}},
	}}
	fields := map[string]bool{"*": true, "read": true, "write": true, "row": true, "new": true, "other": true, "value": true, "match": true}
	got := make(map[string]bool)
	collectPolicyFields(policy, "target", fields, got)
	want := map[string]bool{"read": true, "write": true, "row": true, "new": true, "value": true, "match": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("field dependencies = %v, want %v", got, want)
	}
}

func TestPendingSchemaFieldsIncludeWidenAndPhysicalDrop(t *testing.T) {
	old := c.Definition{ID: "schema", Schema: &c.Schema{Properties: []c.Property{{ID: "field", DataType: "string"}}}}
	policy := c.PermissionPolicy{Rules: []c.PermissionRule{{Operation: "instance.read", ResourceID: old.ID, ReadFields: []string{"field"}}}}
	for _, change := range []string{"retire", "widen", "drop"} {
		t.Run(change, func(t *testing.T) {
			next := c.Definition{ID: old.ID, Schema: &c.Schema{Properties: append([]c.Property(nil), old.Schema.Properties...)}}
			switch change {
			case "retire":
				next.Schema.Properties[0].Deprecated = true
			case "widen":
				next.Schema.Properties[0].DataType = "text"
			case "drop":
				next.Schema.Properties = nil
			}
			var failure *platform.AccessError
			if err := checkPendingSchemaFields(policy, old, next); !errors.As(err, &failure) || failure.Status != 409 || failure.Code != "field_retirement_in_progress" {
				t.Fatalf("pending %s did not reject reference: %v", change, err)
			}
		})
	}
	unchanged := old
	if err := checkPendingSchemaFields(policy, old, unchanged); err != nil {
		t.Fatal("unchanged field blocked", err)
	}
}
