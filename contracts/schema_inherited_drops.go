package contracts

import (
	"fmt"
	"reflect"
	"sort"
)

// InheritedDroppedField is a server-derived permanent reservation of a field
// identity originally declared by an ancestor. It contains no deleted value.
type InheritedDroppedField struct {
	FieldID       string `json:"fieldId"`
	InheritedFrom string `json:"inheritedFrom"`
}

func EffectiveDroppedFieldIDs(s *Schema) []string {
	if s == nil {
		return nil
	}
	out := append([]string(nil), s.DroppedFieldIDs...)
	for _, item := range s.InheritedDroppedFields {
		out = append(out, item.FieldID)
	}
	for _, item := range s.RetainedDeclarations {
		if item.Kind == "droppedField" {
			out = append(out, item.ID)
		}
	}
	return out
}

// ValidateInheritedDroppedFields validates a compiled snapshot. Metadata's
// compiler separately proves the exact authoritative parent-derived list.
func ValidateInheritedDroppedFields(s *Schema) error {
	if s == nil {
		return nil
	}
	if len(s.InheritedDroppedFields) > 0 && (s.Mode != "schema_2_db" || s.StorageLayout != "single" || s.StorageBinding != nil || s.BaseSchemaRef == nil) {
		return fmt.Errorf("继承删除标记仅支持具有基类的托管单表")
	}
	ancestors := map[string]bool{}
	for _, id := range s.AncestorIDs {
		ancestors[id] = true
	}
	ids := map[string]bool{}
	for _, id := range s.DroppedFieldIDs {
		ids[id] = true
	}
	prior := ""
	for _, item := range s.InheritedDroppedFields {
		if !definitionUUID.MatchString(item.FieldID) || !ancestors[item.InheritedFrom] || ids[item.FieldID] || item.FieldID <= prior {
			return fmt.Errorf("继承删除标记来源、顺序或字段标识不合法")
		}
		ids[item.FieldID] = true
		prior = item.FieldID
	}
	for _, item := range s.RetainedDeclarations {
		if item.Kind != "droppedField" {
			continue
		}
		if ids[item.ID] {
			return fmt.Errorf("保留删除标记不能覆盖本地或现祖先标记")
		}
		ids[item.ID] = true
	}
	for _, p := range s.Properties {
		if ids[p.ID] {
			return fmt.Errorf("已删除字段标识不能重新声明")
		}
	}
	return nil
}

func compileInheritedDrops(s *Schema, base *Definition) error {
	if base == nil {
		if len(s.InheritedDroppedFields) > 0 {
			return fmt.Errorf("无基类不能声明继承删除标记")
		}
		return nil
	}
	if err := validateDroppedFields(base.Schema, false); err != nil {
		return err
	}
	items := append([]InheritedDroppedField(nil), base.Schema.InheritedDroppedFields...)
	for _, id := range base.Schema.DroppedFieldIDs {
		items = append(items, InheritedDroppedField{FieldID: id, InheritedFrom: base.ID})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].FieldID < items[j].FieldID })
	if len(s.InheritedDroppedFields) > 0 && !reflect.DeepEqual(s.InheritedDroppedFields, items) {
		return fmt.Errorf("继承删除标记由服务端生成，不能覆盖或伪造来源")
	}
	s.InheritedDroppedFields = items
	return ValidateInheritedDroppedFields(s)
}
