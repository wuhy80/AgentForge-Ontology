package contracts

import "testing"

func TestBoundRecordReadsEqual(t *testing.T) {
	a := &Callable{Input: []Property{{ID: "a", Name: "记录"}}, RecordRead: &ActionRecordRead{SchemaID: "schema", InstanceInputID: "a", FieldIDs: []string{"a", "b"}}}
	f := &Callable{Input: []Property{{ID: "f", Name: "记录"}, {ID: "g", Name: "另一记录"}}, RecordRead: &ActionRecordRead{SchemaID: "schema", InstanceInputID: "f", FieldIDs: []string{"b", "a"}}}
	if !BoundRecordReadsEqual(a, f) {
		t.Fatal("equivalent declarations with different parameter IDs did not match")
	}
	for _, read := range []*ActionRecordRead{
		nil,
		{SchemaID: "other", InstanceInputID: "f", FieldIDs: []string{"a", "b"}},
		{SchemaID: "schema", InstanceInputID: "g", FieldIDs: []string{"a", "b"}},
		{SchemaID: "schema", InstanceInputID: "f", FieldIDs: []string{"a", "c"}},
	} {
		f.RecordRead = read
		if BoundRecordReadsEqual(a, f) || BoundRecordReadsEqual(f, a) {
			t.Fatal("accepted a missing or incompatible declaration")
		}
	}
}
