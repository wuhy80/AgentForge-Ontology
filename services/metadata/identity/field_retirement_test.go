package identity

import (
	"reflect"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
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
