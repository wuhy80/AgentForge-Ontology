package contracts

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
)

const SchemaFamilyRetirementV1 = "retirement-v1"
const SchemaFamilyRemovalV1 = "removal-v1"

func ordinaryRetirementField(p Property) bool {
	return p.Calculation == nil && p.Mapping == nil && p.FileKind == "" && p.BackfillFromFieldID == ""
}

func sameFamilyEnvelope(old, next Definition, drop bool) bool {
	a, b := old, next
	if a.Schema == nil || b.Schema == nil || a.Kind != KindSchema || b.Kind != KindSchema || a.Schema.Mode != "schema_2_db" || b.Schema.Mode != "schema_2_db" || a.Schema.StorageLayout != "single" || b.Schema.StorageLayout != "single" || a.Schema.StorageBinding != nil || b.Schema.StorageBinding != nil {
		return false
	}
	sa, sb := *a.Schema, *b.Schema
	sa.Properties, sb.Properties = nil, nil
	if drop {
		sa.DroppedFieldIDs, sb.DroppedFieldIDs = nil, nil
		sa.InheritedDroppedFields, sb.InheritedDroppedFields = nil, nil
	}
	a.Schema, b.Schema = &sa, &sb
	return reflect.DeepEqual(a, b)
}

func comparableFamilyProperty(p Property) Property { p.EnumValues, p.EnumETag = nil, ""; return p }

// Retirement is a separate operation; only false -> true on ordinary fields.
func ValidateSchemaFamilyRetirement(old, next Definition) ([]Property, error) {
	bad := fmt.Errorf("继承族退役仅允许将普通字段标为已退役，不能同时删除或修改其他声明")
	if !sameFamilyEnvelope(old, next, false) || len(old.Schema.Properties) != len(next.Schema.Properties) {
		return nil, bad
	}
	var changed []Property
	for i, p := range old.Schema.Properties {
		n := next.Schema.Properties[i]
		if p.Deprecated != n.Deprecated {
			if p.Deprecated || !ordinaryRetirementField(p) {
				return nil, bad
			}
			changed = append(changed, n)
			p.Deprecated = true
		}
		if !reflect.DeepEqual(comparableFamilyProperty(p), comparableFamilyProperty(n)) {
			return nil, bad
		}
	}
	if len(changed) == 0 {
		return nil, bad
	}
	return changed, nil
}

// Physical removal requires a prior successful retirement on every member.
// Local tombstones append; inherited tombstones retain the original declarer.
func ValidateSchemaFamilyRemoval(old, next Definition) (SchemaAlteration, error) {
	bad := fmt.Errorf("继承族移除仅允许删除上一当前态已退役的普通字段，永久保留本地或继承删除标记")
	if !sameFamilyEnvelope(old, next, true) || len(next.Schema.Properties) >= len(old.Schema.Properties) {
		return SchemaAlteration{}, bad
	}
	if validateDroppedFields(old.Schema, false) != nil || validateDroppedFields(next.Schema, false) != nil {
		return SchemaAlteration{}, bad
	}
	if len(next.Schema.DroppedFieldIDs) < len(old.Schema.DroppedFieldIDs) || !slices.Equal(old.Schema.DroppedFieldIDs, next.Schema.DroppedFieldIDs[:len(old.Schema.DroppedFieldIDs)]) {
		return SchemaAlteration{}, bad
	}
	prior := map[string]string{}
	for _, id := range old.Schema.DroppedFieldIDs {
		prior[id] = ""
	}
	for _, item := range old.Schema.InheritedDroppedFields {
		prior[item.FieldID] = item.InheritedFrom
	}
	added := map[string]string{}
	for _, id := range next.Schema.DroppedFieldIDs {
		if origin, ok := prior[id]; ok {
			if origin != "" {
				return SchemaAlteration{}, bad
			}
		} else {
			added[id] = ""
		}
	}
	for _, item := range next.Schema.InheritedDroppedFields {
		if origin, ok := prior[item.FieldID]; ok {
			if origin != item.InheritedFrom {
				return SchemaAlteration{}, bad
			}
		} else {
			added[item.FieldID] = item.InheritedFrom
		}
	}
	for id, origin := range prior {
		found := origin == "" && slices.Contains(next.Schema.DroppedFieldIDs, id)
		for _, item := range next.Schema.InheritedDroppedFields {
			found = found || item.FieldID == id && item.InheritedFrom == origin
		}
		if !found {
			return SchemaAlteration{}, bad
		}
	}
	var dropped []Property
	index := 0
	for _, p := range old.Schema.Properties {
		if index < len(next.Schema.Properties) && p.ID == next.Schema.Properties[index].ID {
			if !reflect.DeepEqual(comparableFamilyProperty(p), comparableFamilyProperty(next.Schema.Properties[index])) {
				return SchemaAlteration{}, bad
			}
			index++
			continue
		}
		origin, ok := added[p.ID]
		if !p.Deprecated || !ordinaryRetirementField(p) || !ok || origin != p.InheritedFrom {
			return SchemaAlteration{}, bad
		}
		delete(added, p.ID)
		dropped = append(dropped, p)
	}
	if index != len(next.Schema.Properties) || len(added) > 0 {
		return SchemaAlteration{}, bad
	}
	// Reuse the existing exact drop planner with detached, flattened tombstones.
	flatten := func(d Definition) Definition {
		s := *d.Schema
		s.Properties = append([]Property(nil), s.Properties...)
		s.Indexes = append([]Index(nil), s.Indexes...)
		for i := range s.Properties {
			s.Properties[i].InheritedFrom = ""
		}
		for i := range s.Indexes {
			s.Indexes[i].InheritedFrom = ""
		}
		s.InheritedDroppedFields = nil
		s.DroppedFieldIDs = EffectiveDroppedFieldIDs(old.Schema)
		sort.Strings(s.DroppedFieldIDs)
		d.Schema = &s
		return d
	}
	a, b := flatten(old), flatten(next)
	for _, p := range dropped {
		b.Schema.DroppedFieldIDs = append(b.Schema.DroppedFieldIDs, p.ID)
	}
	plan, err := ValidateSchemaAlteration(a, b)
	if err != nil || len(plan.Widened) > 0 || len(plan.Rebound) > 0 {
		return SchemaAlteration{}, bad
	}
	plan.Dropped = dropped
	return plan, nil
}
