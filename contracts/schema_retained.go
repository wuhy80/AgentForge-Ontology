package contracts

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
)

// RetainedDeclaration preserves an original ancestor's declaration after a
// controlled reparent. RetainedBy is the current model or a current ancestor;
// DeclaredBy remains the original source, which need not be a current ancestor.
// It is server-derived metadata and contains no business or deleted values.
type RetainedDeclaration struct {
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	DeclaredBy string `json:"declaredBy"`
	RetainedBy string `json:"retainedBy"`
}

func retainedKey(item RetainedDeclaration) string { return item.Kind + ":" + item.ID }

func SortRetainedDeclarations(items []RetainedDeclaration) {
	sort.Slice(items, func(i, j int) bool { return retainedKey(items[i]) < retainedKey(items[j]) })
}

func retainedOrigin(s *Schema, kind, id string) (RetainedDeclaration, bool) {
	for _, item := range s.RetainedDeclarations {
		if item.Kind == kind && item.ID == id {
			return item, true
		}
	}
	return RetainedDeclaration{}, false
}

func RetainedDeclarationOrigin(s *Schema, kind, id string) (RetainedDeclaration, bool) {
	if s == nil {
		return RetainedDeclaration{}, false
	}
	return retainedOrigin(s, kind, id)
}

func ValidateRetainedDeclarations(id string, s *Schema) error {
	if s == nil || len(s.RetainedDeclarations) == 0 {
		return nil
	}
	bad := fmt.Errorf("保留声明的原始来源、承担模型、顺序或字段身份不合法")
	if s.Mode != "schema_2_db" || s.StorageLayout != "single" || s.StorageBinding != nil || len(s.RetainedDeclarations) > 512 {
		return bad
	}
	owners := map[string]bool{id: true}
	for _, ancestor := range s.AncestorIDs {
		owners[ancestor] = true
	}
	prior := ""
	for _, item := range s.RetainedDeclarations {
		key := retainedKey(item)
		if !definitionUUID.MatchString(item.ID) || !definitionUUID.MatchString(item.DeclaredBy) || item.DeclaredBy == item.RetainedBy || !owners[item.RetainedBy] || key <= prior {
			return bad
		}
		prior = key
		found := false
		switch item.Kind {
		case "field":
			for _, p := range s.Properties {
				found = found || p.ID == item.ID && p.InheritedFrom == item.DeclaredBy
			}
		case "index":
			for _, index := range s.Indexes {
				found = found || index.ID == item.ID && index.InheritedFrom == item.DeclaredBy
			}
		case "droppedField":
			found = true
			for _, p := range s.Properties {
				if p.ID == item.ID {
					found = false
				}
			}
		default:
			return bad
		}
		if !found {
			return bad
		}
	}
	return nil
}

// Called before expanding fields. Only own retained declarations are local;
// ancestor retention is derived from the authoritative parent like its fields.
func compileRetainedDeclarations(id string, s *Schema, base *Definition) error {
	var expected []RetainedDeclaration
	if base != nil {
		expected = append(expected, base.Schema.RetainedDeclarations...)
	}
	for _, item := range s.RetainedDeclarations {
		if item.RetainedBy == id {
			expected = append(expected, item)
		}
	}
	SortRetainedDeclarations(expected)
	for _, supplied := range s.RetainedDeclarations {
		if supplied.RetainedBy == id {
			continue
		}
		found := false
		for _, derived := range expected {
			found = found || reflect.DeepEqual(supplied, derived)
		}
		if !found {
			return fmt.Errorf("父模型保留声明由服务端生成，不能覆盖或伪造")
		}
	}
	s.RetainedDeclarations = expected
	return nil
}

// LocalSchemaDeclarations includes retained declarations owned by this model,
// while removing derived ancestor metadata. It returns a detached definition.
func LocalSchemaDeclarations(d Definition) Definition {
	raw, _ := json.Marshal(d)
	var out Definition
	_ = json.Unmarshal(raw, &out)
	if out.Schema == nil {
		return out
	}
	s := out.Schema
	s.AncestorIDs, s.InheritedDroppedFields = nil, nil
	var retained []RetainedDeclaration
	for _, item := range s.RetainedDeclarations {
		if item.RetainedBy == out.ID {
			retained = append(retained, item)
		}
	}
	s.RetainedDeclarations = retained
	var fields []Property
	for _, p := range s.Properties {
		mark, own := retainedOrigin(s, "field", p.ID)
		if p.InheritedFrom == "" || own && mark.RetainedBy == out.ID {
			fields = append(fields, p)
		}
	}
	s.Properties = fields
	var indexes []Index
	for _, index := range s.Indexes {
		mark, own := retainedOrigin(s, "index", index.ID)
		if index.InheritedFrom == "" || own && mark.RetainedBy == out.ID {
			indexes = append(indexes, index)
		}
	}
	s.Indexes = indexes
	return out
}

// RestoreOwnedRetainedDeclarations permits omission by a normal client, while
// rejecting edits or inventions. The supplied current is Metadata authority.
func RestoreOwnedRetainedDeclarations(current *Definition, requested *Definition) error {
	if requested.Schema == nil {
		return nil
	}
	bad := fmt.Errorf("自身保留声明及原始字段不可编辑，且只能由受控换父生成")
	var expected []RetainedDeclaration
	if current != nil && current.Schema != nil {
		for _, item := range current.Schema.RetainedDeclarations {
			if item.RetainedBy == requested.ID {
				expected = append(expected, item)
			}
		}
	}
	var suppliedOwn, suppliedParent []RetainedDeclaration
	for _, item := range requested.Schema.RetainedDeclarations {
		if item.RetainedBy == requested.ID {
			suppliedOwn = append(suppliedOwn, item)
		} else {
			suppliedParent = append(suppliedParent, item)
		}
	}
	if len(suppliedOwn) > 0 && !reflect.DeepEqual(suppliedOwn, expected) {
		return bad
	}
	requested.Schema.RetainedDeclarations = append(suppliedParent, expected...)
	SortRetainedDeclarations(requested.Schema.RetainedDeclarations)
	missingFields, missingIndexes := map[string]Property{}, map[string]Index{}
	for _, item := range expected {
		switch item.Kind {
		case "field":
			var original Property
			for _, p := range current.Schema.Properties {
				if p.ID == item.ID {
					original = p
				}
			}
			found := false
			for _, p := range requested.Schema.Properties {
				if p.ID == item.ID {
					if !reflect.DeepEqual(reparentProperty(p), reparentProperty(original)) {
						return bad
					}
					found = true
				}
			}
			if !found {
				missingFields[item.ID] = original
			}
		case "index":
			var original Index
			for _, index := range current.Schema.Indexes {
				if index.ID == item.ID {
					original = index
				}
			}
			found := false
			for _, index := range requested.Schema.Indexes {
				if index.ID == item.ID {
					if !reflect.DeepEqual(index, original) {
						return bad
					}
					found = true
				}
			}
			if !found {
				missingIndexes[item.ID] = original
			}
		}
	}
	if current != nil && current.Schema != nil {
		for _, p := range current.Schema.Properties {
			if original, missing := missingFields[p.ID]; missing {
				requested.Schema.Properties = append(requested.Schema.Properties, original)
			}
		}
		for _, index := range current.Schema.Indexes {
			if original, missing := missingIndexes[index.ID]; missing {
				requested.Schema.Indexes = append(requested.Schema.Indexes, original)
			}
		}
	}
	return nil
}
