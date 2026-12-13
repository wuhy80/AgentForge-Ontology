package contracts

import "reflect"

// Single-model migration must not impersonate a coordinated inheritance-family
// change. Only locally declared fields and indexes may use these planners.
func SameSchemaInheritance(a, b *Schema) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Abstract != b.Abstract || !reflect.DeepEqual(a.BaseSchemaRef, b.BaseSchemaRef) || !reflect.DeepEqual(a.AncestorIDs, b.AncestorIDs) || !reflect.DeepEqual(a.InheritedDroppedFields, b.InheritedDroppedFields) || !reflect.DeepEqual(a.RetainedDeclarations, b.RetainedDeclarations) {
		return false
	}
	fields := map[string]Property{}
	comparable := func(p Property) Property { p.EnumValues, p.EnumETag = nil, ""; return p }
	for _, p := range a.Properties {
		if p.InheritedFrom != "" {
			fields[p.ID] = comparable(p)
		}
	}
	for _, p := range b.Properties {
		if p.InheritedFrom == "" {
			continue
		}
		before, ok := fields[p.ID]
		if !ok || !reflect.DeepEqual(before, comparable(p)) {
			return false
		}
		delete(fields, p.ID)
	}
	if len(fields) != 0 {
		return false
	}
	indexes := map[string]Index{}
	for _, i := range a.Indexes {
		if i.InheritedFrom != "" {
			indexes[i.ID] = i
		}
	}
	for _, i := range b.Indexes {
		if i.InheritedFrom == "" {
			continue
		}
		before, ok := indexes[i.ID]
		if !ok || !reflect.DeepEqual(before, i) {
			return false
		}
		delete(indexes, i.ID)
	}
	return len(indexes) == 0
}
