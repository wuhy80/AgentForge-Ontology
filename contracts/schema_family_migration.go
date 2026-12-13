package contracts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
)

// SchemaFamilyMigration is an immutable, private Metadata -> Data manifest.
// Member operation IDs are distinct from the family ID and survive every retry.
type SchemaFamilyMigration struct {
	OperationID    string                        `json:"operationId"`
	RootID         string                        `json:"rootId"`
	ChangeKind     string                        `json:"changeKind,omitempty"`
	ManifestDigest string                        `json:"manifestDigest"`
	Members        []SchemaFamilyMigrationMember `json:"members"`
	Context        []CurrentDefinition           `json:"context,omitempty"`
}

type SchemaFamilyMigrationMember struct {
	OperationID string             `json:"operationId"`
	Previous    CurrentDefinition  `json:"previous"`
	Definition  Definition         `json:"definition"`
	Digest      string             `json:"digest"`
	Copies      []SchemaFamilyCopy `json:"copies,omitempty"`
}

type SchemaFamilyMemberResult struct {
	DefinitionID string   `json:"definitionId"`
	Name         string   `json:"name"`
	PreviousETag string   `json:"previousETag"`
	ETag         string   `json:"etag"`
	Status       string   `json:"status,omitempty"`
	Statements   []string `json:"statements,omitempty"`
}

type SchemaFamilyMigrationResult struct {
	OperationID string                     `json:"operationId"`
	Status      string                     `json:"status"`
	Members     []SchemaFamilyMemberResult `json:"members"`
}

// Preview ETag binds the draft and the entire affected current subtree.
type SchemaFamilyPreview struct {
	RootID     string                     `json:"rootId"`
	ETag       string                     `json:"etag"`
	ChangeKind string                     `json:"changeKind,omitempty"`
	Members    []SchemaFamilyMemberResult `json:"members"`
	Ancestors  []SchemaFamilyAncestor     `json:"ancestors,omitempty"`
}

type SchemaFamilyAncestor struct {
	DefinitionID string `json:"definitionId"`
	Name         string `json:"name"`
	ETag         string `json:"etag"`
	Role         string `json:"role"`
}

type SchemaFamilyPublishRequest struct {
	PlanETag string `json:"planETag"`
}

type SchemaFamilyPublication struct {
	ID         string                     `json:"id"`
	TenantID   string                     `json:"tenantId"`
	RootID     string                     `json:"rootId"`
	PlanETag   string                     `json:"planETag"`
	ChangeKind string                     `json:"changeKind,omitempty"`
	Status     string                     `json:"status"`
	Error      string                     `json:"error,omitempty"`
	Members    []SchemaFamilyMemberResult `json:"members"`
	Ancestors  []SchemaFamilyAncestor     `json:"ancestors,omitempty"`
}

func familyDigest(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// SchemaFamilyManifestDigest is independent of input member ordering. The
// operation IDs are included so an old member receipt cannot be substituted.
func SchemaFamilyManifestDigest(root string, members []SchemaFamilyMigrationMember, changeKind ...string) string {
	ordered := append([]SchemaFamilyMigrationMember(nil), members...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Definition.ID < ordered[j].Definition.ID })
	// Preserve the exact digest encoding for already persisted addition plans.
	if len(changeKind) > 0 && changeKind[0] != "" {
		return familyDigest(struct {
			RootID     string                        `json:"rootId"`
			ChangeKind string                        `json:"changeKind"`
			Members    []SchemaFamilyMigrationMember `json:"members"`
		}{root, changeKind[0], ordered})
	}
	return familyDigest(struct {
		RootID  string                        `json:"rootId"`
		Members []SchemaFamilyMigrationMember `json:"members"`
	}{root, ordered})
}

func SchemaFamilyMigrationDigest(m SchemaFamilyMigration) string {
	if m.ChangeKind == SchemaFamilyReparentV1 {
		members := append([]SchemaFamilyMigrationMember(nil), m.Members...)
		sort.Slice(members, func(i, j int) bool { return members[i].Definition.ID < members[j].Definition.ID })
		return familyDigest(struct {
			Version string                        `json:"version"`
			RootID  string                        `json:"rootId"`
			Members []SchemaFamilyMigrationMember `json:"members"`
			Context []CurrentDefinition           `json:"context"`
		}{"schema-family-reparent-v1", m.RootID, members, m.Context})
	}
	return SchemaFamilyManifestDigest(m.RootID, m.Members, m.ChangeKind)
}

// SchemaFamilyMetadataV1 changes only local display names and same-record
// virtual arithmetic operands. Empty ChangeKind retains safe-addition semantics.
const SchemaFamilyMetadataV1 = "metadata-v1"

const SchemaFamilyAlterationV1 = "alteration-v1"

// ValidateSchemaFamilyAlteration permits only lossless ordinary-column widening
// and index field rebinding. It retains every declaration and storage identity;
// retirement, drop, additions and metadata changes cannot be mixed in.
func ValidateSchemaFamilyAlteration(old, next Definition) (SchemaAlteration, error) {
	bad := fmt.Errorf("继承族结构更新仅支持普通列无损扩型与既有索引字段切换")
	if old.Schema == nil || next.Schema == nil || len(old.Schema.Properties) != len(next.Schema.Properties) || len(old.Schema.Indexes) != len(next.Schema.Indexes) {
		return SchemaAlteration{}, bad
	}
	a, b := old, next
	sa, sb := *old.Schema, *next.Schema
	sa.Properties, sa.Indexes, sb.Properties, sb.Indexes = nil, nil, nil, nil
	a.Schema, b.Schema = &sa, &sb
	if !reflect.DeepEqual(a, b) {
		return SchemaAlteration{}, bad
	}
	for i, property := range old.Schema.Properties {
		other := next.Schema.Properties[i]
		property.EnumValues, property.EnumETag, other.EnumValues, other.EnumETag = nil, "", nil, ""
		property.DataType, property.Precision = other.DataType, other.Precision
		if !reflect.DeepEqual(property, other) {
			return SchemaAlteration{}, bad
		}
	}
	for i, index := range old.Schema.Indexes {
		other := next.Schema.Indexes[i]
		index.FieldIDs = other.FieldIDs
		if !reflect.DeepEqual(index, other) {
			return SchemaAlteration{}, bad
		}
	}
	strip := func(d Definition) Definition {
		s := *d.Schema
		s.Properties = append([]Property(nil), s.Properties...)
		s.Indexes = append([]Index(nil), s.Indexes...)
		for i := range s.Properties {
			s.Properties[i].InheritedFrom = ""
		}
		for i := range s.Indexes {
			s.Indexes[i].InheritedFrom = ""
		}
		d.Schema = &s
		return d
	}
	plan, err := ValidateSchemaAlteration(strip(old), strip(next))
	if err != nil || len(plan.Dropped) != 0 {
		return SchemaAlteration{}, bad
	}
	for i, field := range plan.Widened {
		for _, target := range next.Schema.Properties {
			if target.ID == field.ID {
				plan.Widened[i] = target
			}
		}
	}
	for i, index := range plan.Rebound {
		for _, target := range next.Schema.Indexes {
			if target.ID == index.ID {
				plan.Rebound[i] = target
			}
		}
	}
	return plan, nil
}

func familyMetadataProperty(p Property) Property {
	p.Name = ""
	p.EnumValues, p.EnumETag = nil, ""
	if p.Calculation != nil && p.Calculation.Strategy == "virtual" && p.Calculation.Expression.Relation == nil {
		calculation := *p.Calculation
		calculation.Expression.Args = nil
		p.Calculation = &calculation
	}
	return p
}

// ValidateSchemaFamilyMetadata never opens structural changes, relation formulas,
// stored expressions, constraints or provenance. Data still verifies the exact
// old/target physical shape, and performs no DDL, backfill or row ETag updates.
func ValidateSchemaFamilyMetadata(old, next Definition) error {
	bad := fmt.Errorf("继承族元数据更新仅支持字段/索引展示名与同记录虚拟公式输入")
	if old.Schema == nil || next.Schema == nil || old.Kind != KindSchema || next.Kind != KindSchema || old.Schema.Mode != "schema_2_db" || next.Schema.Mode != "schema_2_db" || old.Schema.StorageLayout != "single" || next.Schema.StorageLayout != "single" || old.Schema.StorageBinding != nil || next.Schema.StorageBinding != nil {
		return bad
	}
	a, b := old, next
	sa, sb := *old.Schema, *next.Schema
	sa.Properties, sa.Indexes, sb.Properties, sb.Indexes = nil, nil, nil, nil
	a.Schema, b.Schema = &sa, &sb
	if !reflect.DeepEqual(a, b) || len(old.Schema.Properties) != len(next.Schema.Properties) || len(old.Schema.Indexes) != len(next.Schema.Indexes) || familyDigest(old) == familyDigest(next) {
		return bad
	}
	for i, property := range old.Schema.Properties {
		if !reflect.DeepEqual(familyMetadataProperty(property), familyMetadataProperty(next.Schema.Properties[i])) {
			return bad
		}
	}
	for i, index := range old.Schema.Indexes {
		other := next.Schema.Indexes[i]
		index.Name, other.Name = "", ""
		if !reflect.DeepEqual(index, other) {
			return bad
		}
	}
	return ValidateCalculations(next.Schema)
}

// ValidateSchemaFamilyAddition deliberately opens only the inherited part of
// the additive planner. Reparenting, abstract changes and existing-field edits
// remain forbidden, including edits ignored by the single-model physical plan.
func ValidateSchemaFamilyAddition(old, next Definition) (SchemaAddition, error) {
	bad := fmt.Errorf("继承族首批仅支持保留原有字段、索引及继承结构的安全追加")
	if old.Schema == nil || next.Schema == nil {
		return SchemaAddition{}, bad
	}
	a, b := old.Schema, next.Schema
	if a.Abstract != b.Abstract || !reflect.DeepEqual(a.BaseSchemaRef, b.BaseSchemaRef) || !reflect.DeepEqual(a.AncestorIDs, b.AncestorIDs) {
		return SchemaAddition{}, bad
	}
	before, after := old, next
	beforeSchema, afterSchema := *a, *b
	beforeSchema.Properties, beforeSchema.Indexes = nil, nil
	afterSchema.Properties, afterSchema.Indexes = nil, nil
	before.Schema, after.Schema = &beforeSchema, &afterSchema
	if !reflect.DeepEqual(before, after) {
		return SchemaAddition{}, bad
	}
	fields := map[string]Property{}
	for _, p := range b.Properties {
		fields[p.ID] = p
	}
	for _, p := range a.Properties {
		n, ok := fields[p.ID]
		p.EnumValues, p.EnumETag, n.EnumValues, n.EnumETag = nil, "", nil, ""
		if !ok || !reflect.DeepEqual(p, n) {
			return SchemaAddition{}, bad
		}
	}
	indexes := map[string]Index{}
	for _, idx := range b.Indexes {
		indexes[idx.ID] = idx
	}
	for _, idx := range a.Indexes {
		if n, ok := indexes[idx.ID]; !ok || !reflect.DeepEqual(idx, n) {
			return SchemaAddition{}, bad
		}
	}
	// Remove only provenance in detached copies before invoking the existing
	// safety checks; the returned plan retains the original target provenance.
	strip := func(d Definition) Definition {
		s := *d.Schema
		s.Properties = append([]Property(nil), s.Properties...)
		s.Indexes = append([]Index(nil), s.Indexes...)
		for i := range s.Properties {
			s.Properties[i].InheritedFrom = ""
		}
		for i := range s.Indexes {
			s.Indexes[i].InheritedFrom = ""
		}
		d.Schema = &s
		return d
	}
	plan, err := ValidateSchemaAddition(strip(old), strip(next))
	if err != nil {
		return SchemaAddition{}, err
	}
	for i, p := range plan.Properties {
		if p.BackfillFromFieldID != "" {
			return SchemaAddition{}, fmt.Errorf("继承族追加暂不支持复制回填指令")
		}
		plan.Properties[i] = fields[p.ID]
	}
	for i, idx := range plan.Indexes {
		plan.Indexes[i] = indexes[idx.ID]
	}
	return plan, nil
}

// ValidateSchemaFamilyMigration verifies the self-contained portion of a
// manifest. Metadata additionally proves completeness under its tenant guard;
// Data additionally compares every Previous with its persisted gate snapshot.
func ValidateSchemaFamilyMigration(m SchemaFamilyMigration) error {
	bad := fmt.Errorf("继承族迁移清单不完整、身份不一致或摘要不匹配")
	if !definitionUUID.MatchString(m.OperationID) || !definitionUUID.MatchString(m.RootID) || len(m.Members) < 1 || len(m.Members) > MaxSchemaFamily || m.ChangeKind != "" && m.ChangeKind != SchemaFamilyMetadataV1 && m.ChangeKind != SchemaFamilyAlterationV1 && m.ChangeKind != SchemaFamilyRetirementV1 && m.ChangeKind != SchemaFamilyRemovalV1 && m.ChangeKind != SchemaFamilyCopyV1 && m.ChangeKind != SchemaFamilyAbstractV1 && m.ChangeKind != SchemaFamilyReparentV1 || m.ManifestDigest != SchemaFamilyMigrationDigest(m) || m.ChangeKind != SchemaFamilyReparentV1 && len(m.Context) > 0 {
		return bad
	}
	if err := validateFamilyCopyInstructions(m); err != nil {
		return err
	}
	if raw, err := json.Marshal(m); err != nil || len(raw) > MaxDataRequestBytes {
		return fmt.Errorf("继承族迁移清单超过请求预算")
	}
	tenant := ""
	members := map[string]SchemaFamilyMigrationMember{}
	operations := map[string]bool{m.OperationID: true}
	for _, item := range m.Members {
		old, next := item.Previous.Definition, item.Definition
		if _, duplicate := members[next.ID]; duplicate || !definitionUUID.MatchString(next.ID) || !definitionUUID.MatchString(item.OperationID) || operations[item.OperationID] || item.Previous.Status != "active" || item.Previous.ETag != familyDigest(old) || item.Digest != familyDigest(next) || old.ID != next.ID || old.TenantID != next.TenantID || next.TenantID == "" || len(next.TenantID) > 128 {
			return bad
		}
		if tenant != "" && tenant != next.TenantID {
			return bad
		}
		tenant = next.TenantID
		operations[item.OperationID], members[next.ID] = true, item
		var addition SchemaAddition
		if m.ChangeKind == SchemaFamilyReparentV1 {
			var err error
			addition, err = ValidateSchemaFamilyReparent(old, next)
			if err != nil {
				return err
			}
		} else if m.ChangeKind == SchemaFamilyAbstractV1 {
			if err := ValidateSchemaFamilyAbstract(old, next, next.ID == m.RootID); err != nil {
				return err
			}
		} else if m.ChangeKind == SchemaFamilyCopyV1 {
			var err error
			addition, err = ValidateSchemaFamilyCopy(old, next, item.Copies)
			if err != nil {
				return err
			}
		} else if m.ChangeKind == SchemaFamilyRetirementV1 {
			fields, err := ValidateSchemaFamilyRetirement(old, next)
			if err != nil {
				return err
			}
			addition.Properties = fields
		} else if m.ChangeKind == SchemaFamilyRemovalV1 {
			plan, err := ValidateSchemaFamilyRemoval(old, next)
			if err != nil {
				return err
			}
			addition.Properties = plan.Dropped
		} else if m.ChangeKind == SchemaFamilyAlterationV1 {
			alteration, err := ValidateSchemaFamilyAlteration(old, next)
			if err != nil {
				return err
			}
			addition.Properties, addition.Indexes = alteration.Widened, alteration.Rebound
		} else if m.ChangeKind == SchemaFamilyMetadataV1 {
			if err := ValidateSchemaFamilyMetadata(old, next); err != nil {
				return err
			}
			for i, property := range next.Schema.Properties {
				before := old.Schema.Properties[i]
				before.EnumValues, before.EnumETag, property.EnumValues, property.EnumETag = nil, "", nil, ""
				if !reflect.DeepEqual(before, property) {
					addition.Properties = append(addition.Properties, property)
				}
			}
			for i, index := range next.Schema.Indexes {
				if !reflect.DeepEqual(old.Schema.Indexes[i], index) {
					addition.Indexes = append(addition.Indexes, index)
				}
			}
		} else {
			var err error
			addition, err = ValidateSchemaFamilyAddition(old, next)
			if err != nil {
				return err
			}
		}
		// Only the root's local declarations may change. Descendant changes
		// must be the root's derived items, never their own local declarations.
		origin := m.RootID
		if next.ID == m.RootID {
			origin = ""
		}
		for _, property := range addition.Properties {
			if m.ChangeKind == SchemaFamilyReparentV1 {
				continue
			}
			if property.InheritedFrom != origin {
				return bad
			}
		}
		for _, index := range addition.Indexes {
			if m.ChangeKind == SchemaFamilyReparentV1 {
				continue
			}
			if index.InheritedFrom != origin {
				return bad
			}
		}
	}
	if _, ok := members[m.RootID]; !ok {
		return bad
	}
	if m.ChangeKind == SchemaFamilyReparentV1 {
		if err := validateFamilyReparentContext(m, members); err != nil {
			return err
		}
	}
	for id, item := range members {
		if id == m.RootID {
			continue
		}
		if item.Definition.Schema.BaseSchemaRef == nil {
			return bad
		}
		parent, ok := members[item.Definition.Schema.BaseSchemaRef.ID]
		if !ok {
			return bad
		}
		containsRoot := false
		for _, ancestor := range item.Definition.Schema.AncestorIDs {
			containsRoot = containsRoot || ancestor == m.RootID
		}
		if !containsRoot {
			return bad
		}
		for _, pair := range [][2]Definition{{item.Previous.Definition, parent.Previous.Definition}, {item.Definition, parent.Definition}} {
			compiled, err := CompileSchemaInheritance(pair[0], &pair[1])
			if err != nil || !reflect.DeepEqual(compiled, pair[0]) {
				return bad
			}
		}
	}
	return nil
}
