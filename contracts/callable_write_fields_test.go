package contracts

import (
	"encoding/json"
	"testing"
)

func TestCallableFieldBindingsCoverValuesMatchesAndReferences(t *testing.T) {
	grant := DataWriteCapability{SchemaID: "s", Operations: []string{"upsert"}, FieldBindings: map[string]string{"amount": "price", "key": "sku", "ref": "owner"}}
	call := &Callable{SideEffects: "dataWrite", DataWrite: []DataWriteCapability{grant}}
	op := TransactionOperation{SchemaID: "s", Operation: "upsert", Values: map[string]json.RawMessage{"amount": json.RawMessage(`"1.25"`)}, Match: &WriteMatch{IndexID: "unique", Values: map[string]json.RawMessage{"key": json.RawMessage(`"k"`)}}, ValueRefs: map[string]TransactionResultReference{"ref": {ClientKey: "earlier"}}}
	bound, ok := BindWriteOperation(call, call, op)
	if !ok || !call.AllowsPreparedWrite(bound) || call.AllowsPreparedWrite(op) || string(bound.Values["price"]) != `"1.25"` || string(bound.Match.Values["sku"]) != `"k"` || bound.ValueRefs["owner"].ClientKey != "earlier" || op.Match.Values["key"] == nil {
		t.Fatal("incomplete or destructive field binding")
	}
	for _, where := range []string{"values", "match", "refs"} {
		bad := TransactionOperation{SchemaID: "s", Operation: "upsert"}
		switch where {
		case "values":
			bad.Values = map[string]json.RawMessage{"unknown": nil}
		case "match":
			bad.Match = &WriteMatch{Values: map[string]json.RawMessage{"unknown": nil}}
		case "refs":
			bad.ValueRefs = map[string]TransactionResultReference{"unknown": {}}
		}
		if _, ok := BindWriteOperation(call, call, bad); ok || call.AllowsPreparedWrite(bad) {
			t.Fatalf("undeclared %s accepted", where)
		}
	}
	for _, bad := range []map[string]string{{}, {"a": "x", "b": "x"}, {"a": " "}} {
		grant.FieldBindings = bad
		if grant.ValidFieldBindings() {
			t.Fatal("invalid declaration accepted")
		}
	}
	grant.FieldBindings = map[string]string{"amount": "other"}
	other := &Callable{SideEffects: "dataWrite", DataWrite: []DataWriteCapability{grant}}
	if _, ok := BindWriteOperation(call, other, op); ok {
		t.Fatal("different caller bindings accepted")
	}
	grant.FieldBindings = nil
	other.DataWrite[0] = grant
	if _, ok := BindWriteOperation(other, other, op); !ok || !other.AllowsPreparedWrite(op) {
		t.Fatal("legacy plan changed")
	}
}
