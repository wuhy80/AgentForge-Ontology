package contracts

import (
	"errors"
	"reflect"
	"slices"
	"strings"
)

// SchemaAlteration is one atomic change to an existing managed table. Its
// columns and indexes must exactly match either the original or final layout.
type SchemaAlteration struct {
	Dropped []Property
	Widened []Property
	Rebound []Index
}

func validateDroppedFields(s *Schema, initial bool) error {
	if err := ValidateInheritedDroppedFields(s); err != nil {
		return err
	}
	if len(s.DroppedFieldIDs) == 0 {
		return nil
	}
	if initial || s.Mode != "schema_2_db" || s.StorageLayout != "single" || s.StorageBinding != nil {
		return errors.New("物理删除标记仅适用于已发布的托管单表")
	}
	seen := map[string]bool{}
	for _, id := range s.DroppedFieldIDs {
		if !sampleUUIDPattern.MatchString(id) || id != strings.ToLower(id) || seen[id] {
			return errors.New("已删除字段标识须为唯一的小写 UUID")
		}
		seen[id] = true
	}
	for _, p := range s.Properties {
		if seen[strings.ToLower(p.ID)] {
			return errors.New("已物理删除的字段 ID 不能复用")
		}
	}
	return nil
}

// AffectedSchemaFields includes dependencies that may have been introduced
// after retirement, and consumers whose type contract would change.
func AffectedSchemaFields(old, next *Schema) []Property {
	current := make(map[string]Property, len(next.Properties))
	for _, p := range next.Properties {
		current[p.ID] = p
	}
	var fields []Property
	for _, p := range old.Properties {
		n, exists := current[p.ID]
		if !exists || !p.Deprecated && n.Deprecated || p.DataType != n.DataType || p.Precision != n.Precision || p.Scale != n.Scale {
			fields = append(fields, p)
		}
	}
	return fields
}

func ValidateSchemaAlteration(old, next Definition) (SchemaAlteration, error) {
	var out SchemaAlteration
	unsupported := errors.New("仅支持同表字段无损扩型、显式移除已退役普通列及索引字段切换")
	a, b := old.Schema, next.Schema
	if a == nil || b == nil || old.Kind != KindSchema || next.Kind != KindSchema || old.ID != next.ID || old.TenantID != next.TenantID ||
		old.CategoryID != next.CategoryID || old.GroupID != next.GroupID || a.Mode != "schema_2_db" || b.Mode != a.Mode || a.StorageLayout != "single" ||
		b.StorageLayout != a.StorageLayout || a.StorageBinding != nil || b.StorageBinding != nil || len(b.Properties) > len(a.Properties) {
		return out, unsupported
	}
	if !SameSchemaInheritance(a, b) {
		return out, unsupported
	}
	if err := validateDroppedFields(b, false); err != nil {
		return out, err
	}
	if len(b.DroppedFieldIDs) < len(a.DroppedFieldIDs) || !slices.Equal(a.DroppedFieldIDs, b.DroppedFieldIDs[:len(a.DroppedFieldIDs)]) {
		return out, unsupported
	}
	removed := b.DroppedFieldIDs[len(a.DroppedFieldIDs):]
	fields := map[string]Property{}
	for _, p := range b.Properties {
		fields[p.ID] = p
	}
	for _, p := range a.Properties {
		n, exists := fields[p.ID]
		if !exists {
			if !p.Deprecated || p.Mapping != nil || p.Calculation != nil || p.FileKind != "" || !slices.Contains(removed, p.ID) {
				return out, unsupported
			}
			out.Dropped = append(out.Dropped, p)
			continue
		}
		delete(fields, p.ID)
		from, to := migrationProperty(p), migrationProperty(n)
		if reflect.DeepEqual(from, to) {
			continue
		}
		if from.Calculation != nil || from.Mapping != nil || from.FileKind != "" || from.EnumID != "" || from.BackfillFromFieldID != "" {
			return out, unsupported
		}
		text := from.DataType == "string" && (to.DataType == "text" || to.DataType == "longtext") || from.DataType == "text" && to.DataType == "longtext"
		decimal := from.DataType == "decimal" && to.DataType == "decimal" && to.Scale == from.Scale && to.Precision > from.Precision && to.Precision <= 38
		if !text && !decimal {
			return out, unsupported
		}
		from.DataType, from.Precision = to.DataType, to.Precision
		if !reflect.DeepEqual(from, to) {
			return out, unsupported
		}
		out.Widened = append(out.Widened, n)
	}
	if len(fields) != 0 || len(out.Dropped) != len(removed) || len(a.Indexes) != len(b.Indexes) {
		return out, unsupported
	}
	indexes := map[string]Index{}
	for _, idx := range a.Indexes {
		indexes[idx.ID] = idx
	}
	for _, idx := range b.Indexes {
		prior, ok := indexes[idx.ID]
		if !ok || prior.Unique != idx.Unique || prior.Type != idx.Type {
			return out, unsupported
		}
		delete(indexes, idx.ID)
		if !slices.Equal(prior.FieldIDs, idx.FieldIDs) {
			out.Rebound = append(out.Rebound, idx)
		}
	}
	if len(out.Dropped)+len(out.Widened)+len(out.Rebound) == 0 {
		return out, unsupported
	}
	return out, nil
}
