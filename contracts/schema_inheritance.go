package contracts

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// SchemaReference selects a same-tenant, current base by stable identity.
type SchemaReference struct {
	ID string `json:"id"`
}

const MaxSchemaAncestors = 8
const MaxSchemaFamily = 32

// SchemaFamily is private Metadata -> Data discovery. It grants no query access.
type SchemaFamily struct {
	RootID      string              `json:"rootId"`
	Definitions []CurrentDefinition `json:"definitions"`
}

// CompileSchemaInheritance produces the one effective model stored and served
// by Metadata. Only fields with no InheritedFrom are locally declared. A caller
// may omit inherited entries, or return an unmodified effective snapshot.
// Base is the current effective definition; Metadata verifies its live chain.
func CompileSchemaInheritance(d Definition, base *Definition) (Definition, error) {
	data, err := json.Marshal(d)
	if err != nil {
		return Definition{}, err
	}
	var out Definition
	if err = json.Unmarshal(data, &out); err != nil {
		return Definition{}, err
	}
	if base != nil {
		encoded, cloneErr := json.Marshal(base)
		if cloneErr != nil {
			return Definition{}, cloneErr
		}
		var detached Definition
		if cloneErr = json.Unmarshal(encoded, &detached); cloneErr != nil {
			return Definition{}, cloneErr
		}
		base = &detached
	}
	if out.Schema == nil {
		return out, nil
	}
	s := out.Schema
	if s.BaseSchemaRef == nil {
		if err := compileRetainedDeclarations(out.ID, s, nil); err != nil {
			return Definition{}, err
		}
		if err := compileInheritedDrops(s, nil); err != nil {
			return Definition{}, err
		}
		if len(s.AncestorIDs) > 0 {
			return Definition{}, fmt.Errorf("无基类模型不能指定祖先链")
		}
		for _, p := range s.Properties {
			if p.InheritedFrom != "" {
				mark, exists := retainedOrigin(s, "field", p.ID)
				if !exists || mark.RetainedBy != out.ID || mark.DeclaredBy != p.InheritedFrom {
					return Definition{}, fmt.Errorf("无基类模型不能声明继承字段")
				}
			}
		}
		for _, idx := range s.Indexes {
			if idx.InheritedFrom != "" {
				mark, exists := retainedOrigin(s, "index", idx.ID)
				if !exists || mark.RetainedBy != out.ID || mark.DeclaredBy != idx.InheritedFrom {
					return Definition{}, fmt.Errorf("无基类模型不能声明继承索引")
				}
			}
		}
		if s.Abstract && (s.Mode != "schema_2_db" || s.StorageLayout != "single" || s.StorageBinding != nil) {
			return Definition{}, fmt.Errorf("抽象模型仅支持平台托管单表")
		}
		if err := ValidateRetainedDeclarations(out.ID, s); err != nil {
			return Definition{}, err
		}
		if err := ValidateInheritedDroppedFields(s); err != nil {
			return Definition{}, err
		}
		return out, nil
	}
	if !definitionUUID.MatchString(s.BaseSchemaRef.ID) || s.BaseSchemaRef.ID == out.ID || base == nil || base.ID != s.BaseSchemaRef.ID || base.TenantID != out.TenantID || base.Kind != KindSchema || base.Schema == nil {
		return Definition{}, fmt.Errorf("基类必须是同租户的有效模型，且不能引用自身")
	}
	if s.Mode != "schema_2_db" || s.StorageLayout != "single" || s.StorageBinding != nil || base.Schema.Mode != "schema_2_db" || base.Schema.StorageLayout != "single" || base.Schema.StorageBinding != nil {
		return Definition{}, fmt.Errorf("单继承仅支持平台托管单表模型")
	}
	ancestors := append(append([]string(nil), base.Schema.AncestorIDs...), base.ID)
	if len(ancestors) > MaxSchemaAncestors {
		return Definition{}, fmt.Errorf("继承链超过%d层", MaxSchemaAncestors)
	}
	seen := map[string]bool{}
	for _, id := range ancestors {
		if id == out.ID || !definitionUUID.MatchString(id) || seen[id] {
			return Definition{}, fmt.Errorf("继承链含循环或无效标识")
		}
		seen[id] = true
	}
	if len(s.AncestorIDs) > 0 && !reflect.DeepEqual(s.AncestorIDs, ancestors) {
		return Definition{}, fmt.Errorf("祖先链由服务端生成，不能覆盖")
	}
	s.AncestorIDs = ancestors
	if err := compileRetainedDeclarations(out.ID, s, base); err != nil {
		return Definition{}, err
	}
	if err := compileInheritedDrops(s, base); err != nil {
		return Definition{}, err
	}
	fields := make([]Property, 0, len(base.Schema.Properties)+len(s.Properties))
	fieldByID := map[string]Property{}
	names := map[string]bool{}
	for _, source := range base.Schema.Properties {
		if source.Calculation != nil && source.Calculation.Expression.Relation != nil {
			return Definition{}, fmt.Errorf("暂不继承引用精确关系端点的计算属性")
		}
		p := source
		if p.InheritedFrom == "" {
			p.InheritedFrom = base.ID
		}
		// These are per-publication data-copy instructions, not inherited rules.
		p.BackfillFromFieldID = ""
		p.EnumValues, p.EnumETag = nil, ""
		mark, retained := retainedOrigin(s, "field", p.ID)
		if !seen[p.InheritedFrom] && (!retained || mark.DeclaredBy != p.InheritedFrom) || p.ID == "" {
			return Definition{}, fmt.Errorf("继承字段声明来源不合法")
		}
		fieldByID[p.ID] = p
		names[strings.ToLower(strings.TrimSpace(p.Name))] = true
		fields = append(fields, p)
	}
	returnedFields := map[string]bool{}
	for _, p := range s.Properties {
		if p.InheritedFrom != "" {
			mark, own := retainedOrigin(s, "field", p.ID)
			if own && mark.RetainedBy == out.ID && mark.DeclaredBy == p.InheritedFrom {
				if _, exists := fieldByID[p.ID]; exists || names[strings.ToLower(strings.TrimSpace(p.Name))] {
					return Definition{}, fmt.Errorf("保留字段与新父模型字段冲突，不能按同名接管")
				}
				fields = append(fields, p)
				fieldByID[p.ID], names[strings.ToLower(strings.TrimSpace(p.Name))] = p, true
				continue
			}
			expected, exists := fieldByID[p.ID]
			p.EnumValues, p.EnumETag = nil, ""
			if !exists || returnedFields[p.ID] || !reflect.DeepEqual(p, expected) {
				return Definition{}, fmt.Errorf("继承字段不能覆盖、删除约束或伪造来源")
			}
			returnedFields[p.ID] = true
			continue
		}
		if _, exists := fieldByID[p.ID]; p.ID != "" && exists {
			return Definition{}, fmt.Errorf("本地字段不能覆盖继承字段标识")
		}
		if names[strings.ToLower(strings.TrimSpace(p.Name))] {
			return Definition{}, fmt.Errorf("本地字段不能覆盖继承字段名称")
		}
		fields = append(fields, p)
	}
	if len(fields) > 128 {
		return Definition{}, fmt.Errorf("有效模型最多包含128个字段")
	}
	s.Properties = fields
	indexes := make([]Index, 0, len(base.Schema.Indexes)+len(s.Indexes))
	indexByID := map[string]Index{}
	indexNames := map[string]bool{}
	for _, source := range base.Schema.Indexes {
		idx := source
		if idx.InheritedFrom == "" {
			idx.InheritedFrom = base.ID
		}
		mark, retained := retainedOrigin(s, "index", idx.ID)
		if !seen[idx.InheritedFrom] && (!retained || mark.DeclaredBy != idx.InheritedFrom) || idx.ID == "" {
			return Definition{}, fmt.Errorf("继承索引声明来源不合法")
		}
		indexByID[idx.ID] = idx
		indexNames[strings.ToLower(strings.TrimSpace(idx.Name))] = true
		indexes = append(indexes, idx)
	}
	returnedIndexes := map[string]bool{}
	for _, idx := range s.Indexes {
		if idx.InheritedFrom != "" {
			mark, own := retainedOrigin(s, "index", idx.ID)
			if own && mark.RetainedBy == out.ID && mark.DeclaredBy == idx.InheritedFrom {
				if _, exists := indexByID[idx.ID]; exists || indexNames[strings.ToLower(strings.TrimSpace(idx.Name))] {
					return Definition{}, fmt.Errorf("保留索引与新父模型索引冲突")
				}
				indexes = append(indexes, idx)
				indexByID[idx.ID], indexNames[strings.ToLower(strings.TrimSpace(idx.Name))] = idx, true
				continue
			}
			expected, exists := indexByID[idx.ID]
			if !exists || returnedIndexes[idx.ID] || !reflect.DeepEqual(idx, expected) {
				return Definition{}, fmt.Errorf("继承索引不能覆盖或伪造来源")
			}
			returnedIndexes[idx.ID] = true
			continue
		}
		if _, exists := indexByID[idx.ID]; idx.ID != "" && exists {
			return Definition{}, fmt.Errorf("本地索引不能覆盖继承索引标识")
		}
		if indexNames[strings.ToLower(strings.TrimSpace(idx.Name))] {
			return Definition{}, fmt.Errorf("本地索引不能覆盖继承索引名称")
		}
		indexes = append(indexes, idx)
	}
	s.Indexes = indexes
	if len(s.Indexes) == 0 {
		s.Indexes = nil
	}
	if err := ValidateInheritedDroppedFields(s); err != nil {
		return Definition{}, err
	}
	if err := ValidateRetainedDeclarations(out.ID, s); err != nil {
		return Definition{}, err
	}
	return out, nil
}
