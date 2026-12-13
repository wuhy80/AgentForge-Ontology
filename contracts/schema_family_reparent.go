package contracts

import (
	"fmt"
	"reflect"
	"sort"
)

const SchemaFamilyReparentV1 = "reparent-v1"

func reparentProperty(p Property) Property { p.EnumValues, p.EnumETag = nil, ""; return p }

func reparentEnvelope(d Definition) Definition {
	s := *d.Schema
	s.BaseSchemaRef, s.AncestorIDs, s.Properties, s.Indexes, s.InheritedDroppedFields, s.RetainedDeclarations = nil, nil, nil, nil, nil, nil
	d.Schema = &s
	return d
}

func validateFamilyReparentContext(m SchemaFamilyMigration, members map[string]SchemaFamilyMigrationMember) error {
	bad := fmt.Errorf("换父类缺少完整新旧祖先证据或保留声明不符合原始快照")
	if len(m.Context) < 1 || len(m.Context) > 2*MaxSchemaAncestors {
		return bad
	}
	root := members[m.RootID]
	contexts := map[string]Definition{}
	wanted := map[string]bool{}
	for _, id := range append(append([]string(nil), root.Previous.Definition.Schema.AncestorIDs...), root.Definition.Schema.AncestorIDs...) {
		wanted[id] = true
	}
	if len(wanted) != len(m.Context) {
		return bad
	}
	prior := ""
	for _, context := range m.Context {
		d := context.Definition
		if !wanted[d.ID] || d.ID <= prior || members[d.ID].OperationID != "" || d.TenantID != root.Definition.TenantID || context.Status != "active" || d.Kind != KindSchema || d.Schema == nil || context.ETag != familyDigest(d) {
			return bad
		}
		contexts[d.ID], prior = d, d.ID
	}
	compile := func(d Definition) (Definition, error) {
		var parent *Definition
		if d.Schema.BaseSchemaRef != nil {
			p, ok := contexts[d.Schema.BaseSchemaRef.ID]
			if !ok {
				return Definition{}, bad
			}
			parent = &p
		}
		return CompileSchemaInheritance(d, parent)
	}
	for _, context := range m.Context {
		compiled, err := compile(context.Definition)
		if err != nil || !reflect.DeepEqual(compiled, context.Definition) {
			return bad
		}
	}
	compiled, err := compile(root.Previous.Definition)
	if err != nil || !reflect.DeepEqual(compiled, root.Previous.Definition) {
		return bad
	}
	var parent *Definition
	if root.Definition.Schema.BaseSchemaRef != nil {
		p, ok := contexts[root.Definition.Schema.BaseSchemaRef.ID]
		if !ok {
			return bad
		}
		parent = &p
	}
	compiled, err = CompileSchemaReparent(root.Previous.Definition, root.Definition, parent)
	if err != nil || !reflect.DeepEqual(compiled, root.Definition) {
		return bad
	}
	for _, item := range m.Members {
		if item.Definition.ID == m.RootID {
			continue
		}
		if item.Previous.Definition.Schema.BaseSchemaRef == nil || item.Definition.Schema.BaseSchemaRef == nil || item.Previous.Definition.Schema.BaseSchemaRef.ID != item.Definition.Schema.BaseSchemaRef.ID {
			return bad
		}
		p, ok := members[item.Definition.Schema.BaseSchemaRef.ID]
		if !ok {
			return bad
		}
		compiled, err := CompileSchemaInheritance(LocalSchemaDeclarations(item.Previous.Definition), &p.Definition)
		if err != nil || !reflect.DeepEqual(compiled, item.Definition) {
			return bad
		}
	}
	return nil
}

func SortSchemaFamilyContext(items []CurrentDefinition) {
	sort.Slice(items, func(i, j int) bool { return items[i].Definition.ID < items[j].Definition.ID })
}

// CompileSchemaReparent is the only constructor for own retained declarations.
// Every old declaration/value identity survives. New parent declarations are
// appended through the normal compiler and checked by the safe physical plan.
func CompileSchemaReparent(old, requested Definition, base *Definition) (Definition, error) {
	bad := fmt.Errorf("换父类须单独保存，保留原有字段、索引、来源和删除预约；不能混合本地声明或配置修改")
	if old.Schema == nil || requested.Schema == nil || reflect.DeepEqual(old.Schema.BaseSchemaRef, requested.Schema.BaseSchemaRef) || !reflect.DeepEqual(reparentEnvelope(old), reparentEnvelope(requested)) {
		return Definition{}, bad
	}
	local := LocalSchemaDeclarations(old)
	local.Schema.BaseSchemaRef = requested.Schema.BaseSchemaRef
	local.Schema.RetainedDeclarations, local.Schema.Properties, local.Schema.Indexes = nil, nil, nil
	var requestedLocalFields, oldLocalFields []Property
	var requestedLocalIndexes, oldLocalIndexes []Index
	for _, p := range requested.Schema.Properties {
		if p.InheritedFrom == "" {
			requestedLocalFields = append(requestedLocalFields, reparentProperty(p))
		}
	}
	for _, p := range old.Schema.Properties {
		if p.InheritedFrom == "" {
			oldLocalFields = append(oldLocalFields, reparentProperty(p))
			local.Schema.Properties = append(local.Schema.Properties, p)
		}
	}
	for _, index := range requested.Schema.Indexes {
		if index.InheritedFrom == "" {
			requestedLocalIndexes = append(requestedLocalIndexes, index)
		}
	}
	for _, index := range old.Schema.Indexes {
		if index.InheritedFrom == "" {
			oldLocalIndexes = append(oldLocalIndexes, index)
			local.Schema.Indexes = append(local.Schema.Indexes, index)
		}
	}
	if !reflect.DeepEqual(requestedLocalFields, oldLocalFields) || !reflect.DeepEqual(requestedLocalIndexes, oldLocalIndexes) {
		return Definition{}, bad
	}
	parentFields := map[string]Property{}
	parentIndexes := map[string]Index{}
	parentDrops := map[string]string{}
	if base != nil {
		for _, p := range base.Schema.Properties {
			if p.InheritedFrom == "" {
				p.InheritedFrom = base.ID
			}
			p.BackfillFromFieldID = ""
			parentFields[p.ID] = p
		}
		for _, index := range base.Schema.Indexes {
			if index.InheritedFrom == "" {
				index.InheritedFrom = base.ID
			}
			parentIndexes[index.ID] = index
		}
		for _, id := range base.Schema.DroppedFieldIDs {
			parentDrops[id] = base.ID
		}
		for _, mark := range base.Schema.InheritedDroppedFields {
			parentDrops[mark.FieldID] = mark.InheritedFrom
		}
		for _, mark := range base.Schema.RetainedDeclarations {
			if mark.Kind == "droppedField" {
				parentDrops[mark.ID] = mark.DeclaredBy
			}
		}
	}
	retain := func(kind, id, source string) {
		local.Schema.RetainedDeclarations = append(local.Schema.RetainedDeclarations, RetainedDeclaration{Kind: kind, ID: id, DeclaredBy: source, RetainedBy: old.ID})
	}
	for _, p := range old.Schema.Properties {
		if p.InheritedFrom == "" {
			continue
		}
		if inherited, exists := parentFields[p.ID]; exists {
			if !reflect.DeepEqual(reparentProperty(p), reparentProperty(inherited)) {
				return Definition{}, fmt.Errorf("新父字段ID与原声明来源或结构冲突，不能接管旧值")
			}
			continue
		}
		local.Schema.Properties = append(local.Schema.Properties, p)
		retain("field", p.ID, p.InheritedFrom)
	}
	for _, index := range old.Schema.Indexes {
		if index.InheritedFrom == "" {
			continue
		}
		if inherited, exists := parentIndexes[index.ID]; exists {
			if !reflect.DeepEqual(index, inherited) {
				return Definition{}, fmt.Errorf("新父索引ID与原声明冲突")
			}
			continue
		}
		local.Schema.Indexes = append(local.Schema.Indexes, index)
		retain("index", index.ID, index.InheritedFrom)
	}
	oldDrops := map[string]string{}
	for _, mark := range old.Schema.InheritedDroppedFields {
		oldDrops[mark.FieldID] = mark.InheritedFrom
	}
	for _, mark := range old.Schema.RetainedDeclarations {
		if mark.Kind == "droppedField" {
			oldDrops[mark.ID] = mark.DeclaredBy
		}
	}
	for id, source := range oldDrops {
		if current, exists := parentDrops[id]; exists {
			if current != source {
				return Definition{}, fmt.Errorf("新旧祖先删除标记的原始来源冲突")
			}
			continue
		}
		retain("droppedField", id, source)
	}
	SortRetainedDeclarations(local.Schema.RetainedDeclarations)
	target, err := CompileSchemaInheritance(local, base)
	if err != nil {
		return Definition{}, err
	}
	if len(requested.Schema.RetainedDeclarations) > 0 && !reflect.DeepEqual(requested.Schema.RetainedDeclarations, target.Schema.RetainedDeclarations) {
		return Definition{}, fmt.Errorf("换父保留声明由服务端生成，不能覆盖或删除")
	}
	if len(requested.Schema.AncestorIDs) > 0 && !reflect.DeepEqual(requested.Schema.AncestorIDs, target.Schema.AncestorIDs) || len(requested.Schema.InheritedDroppedFields) > 0 && !reflect.DeepEqual(requested.Schema.InheritedDroppedFields, target.Schema.InheritedDroppedFields) {
		return Definition{}, fmt.Errorf("新父链及其删除标记由服务端生成")
	}
	for _, supplied := range requested.Schema.Properties {
		if supplied.InheritedFrom == "" {
			continue
		}
		found := false
		for _, expected := range target.Schema.Properties {
			found = found || reflect.DeepEqual(reparentProperty(supplied), reparentProperty(expected))
		}
		if !found {
			return Definition{}, bad
		}
	}
	for _, supplied := range requested.Schema.Indexes {
		if supplied.InheritedFrom == "" {
			continue
		}
		found := false
		for _, expected := range target.Schema.Indexes {
			found = found || reflect.DeepEqual(supplied, expected)
		}
		if !found {
			return Definition{}, bad
		}
	}
	if _, err := ValidateSchemaFamilyReparent(old, target); err != nil {
		return Definition{}, err
	}
	return target, nil
}

// ValidateSchemaFamilyReparent proves the physical subset after provenance is
// independently compiled from old/current context. Old columns/indexes cannot
// disappear or change, while new parent columns use safe-addition semantics.
func ValidateSchemaFamilyReparent(old, next Definition) (SchemaAddition, error) {
	bad := fmt.Errorf("换父只允许保留全部原字段及索引并安全追加新父声明")
	if old.Schema == nil || next.Schema == nil || !reflect.DeepEqual(reparentEnvelope(old), reparentEnvelope(next)) {
		return SchemaAddition{}, bad
	}
	fields := map[string]Property{}
	for _, p := range next.Schema.Properties {
		fields[p.ID] = p
	}
	for _, p := range old.Schema.Properties {
		if n, ok := fields[p.ID]; !ok || !reflect.DeepEqual(reparentProperty(p), reparentProperty(n)) {
			return SchemaAddition{}, bad
		}
	}
	indexes := map[string]Index{}
	for _, index := range next.Schema.Indexes {
		indexes[index.ID] = index
	}
	for _, index := range old.Schema.Indexes {
		if n, ok := indexes[index.ID]; !ok || !reflect.DeepEqual(index, n) {
			return SchemaAddition{}, bad
		}
	}
	strip := func(d Definition) Definition {
		s := *d.Schema
		s.BaseSchemaRef, s.AncestorIDs, s.RetainedDeclarations, s.InheritedDroppedFields, s.DroppedFieldIDs = nil, nil, nil, nil, nil
		s.Properties, s.Indexes = append([]Property(nil), s.Properties...), append([]Index(nil), s.Indexes...)
		for i := range s.Properties {
			s.Properties[i].InheritedFrom = ""
		}
		for i := range s.Indexes {
			s.Indexes[i].InheritedFrom = ""
		}
		d.Schema = &s
		return d
	}
	if len(old.Schema.Properties) == len(next.Schema.Properties) && len(old.Schema.Indexes) == len(next.Schema.Indexes) {
		return SchemaAddition{}, nil
	}
	plan, err := ValidateSchemaFamilyAddition(strip(old), strip(next))
	if err != nil {
		return SchemaAddition{}, err
	}
	for i, p := range plan.Properties {
		plan.Properties[i] = fields[p.ID]
	}
	for i, index := range plan.Indexes {
		plan.Indexes[i] = indexes[index.ID]
	}
	return plan, nil
}
