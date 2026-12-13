package contracts

import (
	"encoding/json"
	"reflect"
	"testing"
)

func inheritanceDefinition(id string) Definition {
	return Definition{ID: id, TenantID: "tenant", Kind: KindSchema, Schema: &Schema{Mode: "schema_2_db", StorageLayout: "single"}}
}

func TestCompileSchemaInheritanceOriginsAndDetachedSnapshots(t *testing.T) {
	root := inheritanceDefinition("10000000-0000-4000-8000-000000000001")
	root.Schema.Abstract = true
	root.Schema.Properties = []Property{{ID: "root-field", Name: "公共字段", DataType: "int64", Required: true, Default: json.RawMessage(`"1"`)}}
	root.Schema.Indexes = []Index{{ID: "root-index", Name: "公共索引", FieldIDs: []string{"root-field"}, Unique: true}}
	child := inheritanceDefinition("10000000-0000-4000-8000-000000000002")
	child.Schema.BaseSchemaRef = &SchemaReference{ID: root.ID}
	child.Schema.Properties = []Property{{ID: "child-field", Name: "子类字段", DataType: "string"}}
	out, err := CompileSchemaInheritance(child, &root)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Schema.Properties) != 2 || out.Schema.Abstract || out.Schema.Properties[0].InheritedFrom != root.ID || out.Schema.Properties[1].InheritedFrom != "" || out.Schema.Indexes[0].InheritedFrom != root.ID || !reflect.DeepEqual(out.Schema.AncestorIDs, []string{root.ID}) {
		t.Fatalf("bad effective inheritance: %+v", out.Schema)
	}
	replay, err := CompileSchemaInheritance(out, &root)
	if err != nil || !reflect.DeepEqual(replay, out) {
		t.Fatalf("effective snapshot round trip changed: %v", err)
	}
	grandchild := inheritanceDefinition("10000000-0000-4000-8000-000000000003")
	grandchild.Schema.BaseSchemaRef = &SchemaReference{ID: out.ID}
	third, err := CompileSchemaInheritance(grandchild, &out)
	if err != nil {
		t.Fatal(err)
	}
	if third.Schema.Properties[0].InheritedFrom != root.ID || third.Schema.Properties[1].InheritedFrom != out.ID || !reflect.DeepEqual(third.Schema.AncestorIDs, []string{root.ID, out.ID}) {
		t.Fatal("original field identity lost")
	}
	out.Schema.Indexes[0].FieldIDs[0] = "mutated"
	if root.Schema.Indexes[0].FieldIDs[0] != "root-field" {
		t.Fatal("effective snapshot aliases parent index")
	}
}

func TestCompileSchemaInheritanceRejectsSpoofingAndUnsupportedBases(t *testing.T) {
	root := inheritanceDefinition("10000000-0000-4000-8000-000000000001")
	root.Schema.Properties = []Property{{ID: "field", Name: "字段", DataType: "string", Required: true}}
	child := inheritanceDefinition("10000000-0000-4000-8000-000000000002")
	child.Schema.BaseSchemaRef = &SchemaReference{ID: root.ID}
	for _, mutate := range []func(*Definition){
		func(d *Definition) {
			d.Schema.Properties = []Property{{ID: "field", Name: "覆盖", DataType: "string"}}
		},
		func(d *Definition) {
			d.Schema.Properties = []Property{{ID: "other", Name: "字段", DataType: "string"}}
		},
		func(d *Definition) {
			d.Schema.Properties = []Property{{ID: "field", Name: "字段", DataType: "string", InheritedFrom: root.ID}}
		},
		func(d *Definition) { d.Schema.AncestorIDs = []string{d.ID} },
		func(d *Definition) { d.Schema.BaseSchemaRef.ID = d.ID },
		func(d *Definition) { d.Schema.StorageBinding = &StorageBinding{DataSourceID: "source"} },
	} {
		encoded, _ := json.Marshal(child)
		var input Definition
		_ = json.Unmarshal(encoded, &input)
		mutate(&input)
		if _, err := CompileSchemaInheritance(input, &root); err == nil {
			t.Fatalf("unsupported inheritance accepted: %+v", input.Schema)
		}
	}
	root.Schema.AncestorIDs = []string{child.ID}
	if _, err := CompileSchemaInheritance(child, &root); err == nil {
		t.Fatal("indirect cycle accepted")
	}
	root.Schema.AncestorIDs = nil
	for i := 0; i < MaxSchemaAncestors; i++ {
		root.Schema.AncestorIDs = append(root.Schema.AncestorIDs, NewID())
	}
	if _, err := CompileSchemaInheritance(child, &root); err == nil {
		t.Fatal("unbounded inheritance chain accepted")
	}
}
