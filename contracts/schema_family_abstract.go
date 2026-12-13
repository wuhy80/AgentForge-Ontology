package contracts

import (
	"fmt"
	"reflect"
)

const SchemaFamilyAbstractV1 = "abstract-v1"

// ValidateSchemaFamilyAbstract changes only the root's instance eligibility.
// Descendants keep their own explicit abstract choice and exact definition.
// Data separately proves absence of root instances and pending producers while
// holding every family gate before changing a concrete model to abstract.
func ValidateSchemaFamilyAbstract(old, next Definition, root bool) error {
	bad := fmt.Errorf("抽象性质转换只能切换根模型的抽象标记，字段、索引、父链及后代自身设置保持")
	if old.Kind != KindSchema || next.Kind != KindSchema || old.Schema == nil || next.Schema == nil || old.Schema.Mode != "schema_2_db" || next.Schema.Mode != "schema_2_db" || old.Schema.StorageLayout != "single" || next.Schema.StorageLayout != "single" || old.Schema.StorageBinding != nil || next.Schema.StorageBinding != nil {
		return bad
	}
	if !root {
		if !reflect.DeepEqual(old, next) {
			return bad
		}
		return nil
	}
	if old.Schema.Abstract == next.Schema.Abstract || !next.Schema.Abstract && len(next.Schema.Properties) == 0 {
		return bad
	}
	a, b := old, next
	sa, sb := *old.Schema, *next.Schema
	sa.Abstract, sb.Abstract = false, false
	a.Schema, b.Schema = &sa, &sb
	if !reflect.DeepEqual(a, b) {
		return bad
	}
	return nil
}
