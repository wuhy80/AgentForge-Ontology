package contracts

import (
	"fmt"
	"reflect"
	"sort"
)

const SchemaFamilyCopyV1 = "copy-v1"

// SchemaFamilyCopy is a per-member, one-time migration instruction. Descendant
// effective properties never inherit BackfillFromFieldID from an ancestor.
type SchemaFamilyCopy struct {
	TargetFieldID string `json:"targetFieldId"`
	SourceFieldID string `json:"sourceFieldId"`
}

// SchemaFamilyCopies derives the immutable instructions from root additions.
// Existing historical copy declarations do not become new copy operations.
func SchemaFamilyCopies(old, next Definition) []SchemaFamilyCopy {
	if old.Schema == nil || next.Schema == nil {
		return nil
	}
	existing := map[string]bool{}
	for _, p := range old.Schema.Properties {
		existing[p.ID] = true
	}
	var out []SchemaFamilyCopy
	for _, p := range next.Schema.Properties {
		if !existing[p.ID] && p.BackfillFromFieldID != "" {
			out = append(out, SchemaFamilyCopy{TargetFieldID: p.ID, SourceFieldID: p.BackfillFromFieldID})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TargetFieldID < out[j].TargetFieldID })
	return out
}

// ValidateSchemaFamilyCopy validates additions and returns an execution-only
// plan containing copy commands. It never mutates the target definition.
func ValidateSchemaFamilyCopy(old, next Definition, copies []SchemaFamilyCopy) (SchemaAddition, error) {
	bad := fmt.Errorf("继承族复制须逐成员使用已有同类型普通字段，新增目标允许空值且无默认值，指令不能继承为永久规则")
	if old.Schema == nil || next.Schema == nil || len(copies) == 0 || len(copies) > 128 {
		return SchemaAddition{}, bad
	}
	before := map[string]Property{}
	for _, p := range old.Schema.Properties {
		before[p.ID] = p
	}
	after := map[string]Property{}
	for _, p := range next.Schema.Properties {
		after[p.ID] = p
	}
	byTarget := map[string]string{}
	prior := ""
	for _, instruction := range copies {
		source, target := before[instruction.SourceFieldID], after[instruction.TargetFieldID]
		if !definitionUUID.MatchString(instruction.TargetFieldID) || !definitionUUID.MatchString(instruction.SourceFieldID) || instruction.TargetFieldID <= prior || before[instruction.TargetFieldID].ID != "" || target.ID == "" || !CanCopySchemaField(source, target) || target.Deprecated {
			return SchemaAddition{}, bad
		}
		if target.InheritedFrom == "" && target.BackfillFromFieldID != source.ID || target.InheritedFrom != "" && target.BackfillFromFieldID != "" {
			return SchemaAddition{}, bad
		}
		byTarget[target.ID], prior = source.ID, target.ID
	}
	// Strip only new, independently proven commands for the strict unchanged
	// envelope/addition validator. Historical commands remain part of identity.
	detached := next
	schema := *next.Schema
	schema.Properties = append([]Property(nil), schema.Properties...)
	for i := range schema.Properties {
		p := &schema.Properties[i]
		if before[p.ID].ID == "" && p.BackfillFromFieldID != "" {
			if byTarget[p.ID] != p.BackfillFromFieldID {
				return SchemaAddition{}, bad
			}
			p.BackfillFromFieldID = ""
		}
	}
	detached.Schema = &schema
	addition, err := ValidateSchemaFamilyAddition(old, detached)
	if err != nil {
		return SchemaAddition{}, err
	}
	for i := range addition.Properties {
		if source, ok := byTarget[addition.Properties[i].ID]; ok {
			addition.Properties[i].BackfillFromFieldID = source
		}
	}
	return addition, nil
}

func validateFamilyCopyInstructions(m SchemaFamilyMigration) error {
	var expected []SchemaFamilyCopy
	for _, item := range m.Members {
		if item.Definition.ID == m.RootID {
			expected = SchemaFamilyCopies(item.Previous.Definition, item.Definition)
			break
		}
	}
	for _, item := range m.Members {
		if m.ChangeKind == SchemaFamilyCopyV1 {
			if len(expected) == 0 || !reflect.DeepEqual(item.Copies, expected) {
				return fmt.Errorf("继承族逐成员复制指令必须与根新增声明完全一致")
			}
		} else if len(item.Copies) != 0 {
			return fmt.Errorf("此继承族更新类型不能包含复制指令")
		}
	}
	return nil
}
