package metadata

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/wuhy80/AgentForge-Ontology/contracts"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

func normalizeName(name string) (string, string, error) {
	name = norm.NFC.String(strings.TrimSpace(name))
	if name == "" || utf8.RuneCountInString(name) > 128 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", "", problem(400, "invalid_name", "名称必须为1到128个字符，且不能包含控制字符")
	}
	return name, cases.Fold().String(name), nil
}

func digestDefinition(d contracts.Definition) string {
	b, _ := json.Marshal(d)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func canonicalDefinition(d *contracts.Definition, assignIDs bool) error {
	var err error
	d.Name, _, err = normalizeName(d.Name)
	if err != nil {
		return err
	}
	if d.CategoryID == "" || d.GroupID == "" {
		return problem(400, "invalid_organization", "分类和分组不可为空")
	}
	count := 0
	for _, present := range []bool{d.Schema != nil, d.Enum != nil, d.Link != nil, d.Action != nil, d.Function != nil} {
		if present {
			count++
		}
	}
	if count != 1 {
		return problem(400, "invalid_definition", "必须且只能包含与kind一致的一份定义正文")
	}
	switch d.Kind {
	case contracts.KindSchema:
		if d.Schema == nil {
			return invalidBody()
		}
		s := d.Schema
		if s.Mode == "schema_to_db" {
			s.Mode = "schema_2_db"
		}
		if s.Mode == "db_to_schema" {
			s.Mode = "db_2_schema"
		}
		if s.StorageLayout == "" {
			s.StorageLayout = "single"
		}
		if (s.Mode != "schema_2_db" && s.Mode != "db_2_schema") || s.StorageLayout != "single" {
			return problem(422, "unsupported_capability", "支持schema_2_db或db_2_schema与single布局")
		}
		if err := validateCompiledInheritance(*d); err != nil {
			return err
		}
		if err := validateProperties(s.Properties, assignIDs); err != nil {
			return err
		}
		if err := contracts.ValidateSchemaCopies(s, false); err != nil {
			return problem(422, "invalid_schema_backfill", err.Error())
		}
		if err := canonicalQualityRules(s, assignIDs); err != nil {
			return err
		}
		if err := contracts.ValidateCalculations(s); err != nil {
			return problem(422, "invalid_calculation", err.Error())
		}
		for _, p := range s.Properties {
			if p.FileKind != "" && (s.Mode != "schema_2_db" || s.StorageBinding != nil || p.Mapping != nil ||
				!p.FileKind.Valid() ||
				p.DataType != "longtext" || !p.Nullable || p.Required || p.ReadOnly || len(p.Default) != 0) {
				return problem(422, "invalid_file_property", "文件属性须为平台托管模型的可空 longtext 属性")
			}
		}
		if s.PanoramaLayer != "" && s.PanoramaLayer != "L1" && s.PanoramaLayer != "L2" && s.PanoramaLayer != "L3" {
			return problem(400, "invalid_panorama_layer", "Schema 层位必须为 L1、L2 或 L3")
		}
		if len(s.Tags) > 20 {
			return problem(400, "invalid_schema_tags", "一个 Schema 最多选择 20 个标签")
		}
		tags := make(map[string]bool, len(s.Tags))
		for i, tag := range s.Tags {
			name := norm.NFC.String(strings.TrimSpace(tag))
			key := cases.Fold().String(name)
			if name == "" || len([]rune(name)) > 32 || tags[key] {
				return problem(400, "invalid_schema_tags", "标签须为 1 到 32 个字符且不能重复")
			}
			s.Tags[i] = name
			tags[key] = true
		}
		if err := canonicalLifecycle(s); err != nil {
			return err
		}
		if err := canonicalStorageMappings(s); err != nil {
			return err
		}
		if len(s.Properties) == 0 && !s.Abstract || len(s.Properties) > 128 {
			return problem(400, "invalid_fields", "属性数必须为1到128")
		}
		fields := map[string]contracts.Property{}
		for _, p := range s.Properties {
			fields[p.ID] = p
		}
		if err := contracts.ValidateFulltextIndexes(s); err != nil {
			return problem(422, "invalid_fulltext_index", err.Error())
		}
		names := map[string]bool{}
		ids := map[string]bool{}
		for i := range s.Indexes {
			idx := &s.Indexes[i]
			if idx.ID == "" && assignIDs {
				idx.ID = contracts.NewID()
			}
			var key string
			idx.Name, key, err = normalizeName(idx.Name)
			if err != nil {
				return err
			}
			if idx.ID == "" || ids[idx.ID] || names[key] || len(idx.FieldIDs) == 0 || len(idx.FieldIDs) > 8 {
				return problem(400, "invalid_index", "索引标识、名称或字段集合不合法")
			}
			ids[idx.ID] = true
			names[key] = true
			seen := map[string]bool{}
			for _, id := range idx.FieldIDs {
				field, ok := fields[id]
				if !ok || seen[id] {
					return problem(400, "invalid_index", "索引引用未知或重复属性")
				}
				if idx.Type != "fulltext" && (field.DataType == "text" || field.DataType == "longtext") {
					return problem(422, "invalid_index", "text / longtext 属性不支持索引")
				}
				seen[id] = true
			}
		}
	case contracts.KindEnum:
		if d.Enum == nil {
			return invalidBody()
		}
		if len(d.Enum.Values) == 0 || len(d.Enum.Values) > 1024 {
			return problem(400, "invalid_enum", "枚举值数量必须为1到1024")
		}
		codes := map[string]bool{}
		for i := range d.Enum.Values {
			v := &d.Enum.Values[i]
			if v.Code == "" || len(v.Code) > 128 || codes[v.Code] || strings.TrimSpace(v.Code) != v.Code {
				return problem(400, "invalid_enum", "枚举code为空、过长或重复")
			}
			codes[v.Code] = true
			v.Label, _, err = normalizeName(v.Label)
			if err != nil {
				return err
			}
		}
	case contracts.KindLink:
		if d.Link == nil {
			return invalidBody()
		}
		l := d.Link
		if l.SourceSchemaID == "" || l.TargetSchemaID == "" {
			return problem(400, "invalid_endpoint", "关系两端必须引用Schema ID")
		}
		if l.ForwardName == "" {
			l.ForwardName = d.Name
		}
		if l.ReverseName == "" {
			l.ReverseName = l.ForwardName + "（反向）"
		}
		l.ForwardName, _, err = normalizeName(l.ForwardName)
		if err != nil {
			return err
		}
		l.ReverseName, _, err = normalizeName(l.ReverseName)
		if err != nil {
			return err
		}
		if l.Cardinality != "1:1" && l.Cardinality != "1:N" && l.Cardinality != "N:1" && l.Cardinality != "N:M" {
			return problem(400, "invalid_cardinality", "关系基数不合法")
		}
		if l.OnDelete != "restrict" {
			return problem(422, "unsupported_capability", "首批仅支持restrict删除策略")
		}
		if err := canonicalLinkMapping(l); err != nil {
			return err
		}
		propertyNames := map[string]bool{}
		for i := range l.Properties {
			field := &l.Properties[i]
			if field.ID == "" && assignIDs {
				field.ID = contracts.NewID()
			}
			name, key, err := normalizeName(field.Name)
			if err != nil {
				return err
			}
			if propertyNames[key] {
				return problem(422, "invalid_link_properties", "关系属性名称重复")
			}
			propertyNames[key] = true
			field.Name = name
		}
		if err := contracts.ValidateLinkProperties(l); err != nil {
			return problem(422, "invalid_link_properties", err.Error())
		}
		if err := contracts.ValidateLinkTopology(l); err != nil {
			return problem(422, "invalid_link_topology", err.Error())
		}
	case contracts.KindAction, contracts.KindFunction:
		c := d.Action
		if d.Kind == contracts.KindFunction {
			c = d.Function
		}
		if c == nil {
			return invalidBody()
		}
		if d.Kind == contracts.KindFunction && len(c.TargetSchemaIDs) != 0 {
			return problem(422, "unsupported_action_target", "关联对象仅支持Action定义，Function不接受targetSchemaIds")
		}
		if len(c.TargetSchemaIDs) > 32 {
			return problem(422, "action_target_budget", "每个动作最多关联32个对象模型")
		}
		targets := map[string]bool{}
		for _, id := range c.TargetSchemaIDs {
			if id == "" || len(id) > 128 || !utf8.ValidString(id) || strings.TrimSpace(id) != id || strings.IndexFunc(id, unicode.IsControl) >= 0 || targets[strings.ToLower(id)] {
				return problem(400, "invalid_action_target", "关联对象标识不能为空、重复、超长或包含首尾空白及控制字符")
			}
			targets[strings.ToLower(id)] = true
		}
		// Targets are a set; equivalent selections must retain the same digest.
		sort.Strings(c.TargetSchemaIDs)
		if err := validateProperties(c.Input, assignIDs); err != nil {
			return err
		}
		for _, p := range append(append([]contracts.Property(nil), c.Input...), c.Output...) {
			if p.InheritedFrom != "" {
				return problem(422, "invalid_schema_inheritance", "调用参数不接受模型继承来源")
			}
		}
		if err := validateProperties(c.Output, assignIDs); err != nil {
			return err
		}
		for _, fields := range [][]contracts.Property{c.Input, c.Output} {
			for _, field := range fields {
				if field.Deprecated || field.BackfillFromFieldID != "" {
					return problem(422, "invalid_schema_backfill", "回填与退役标记仅用于对象属性")
				}
			}
		}
		for _, p := range append(append([]contracts.Property(nil), c.Input...), c.Output...) {
			if p.Calculation != nil {
				return problem(422, "invalid_calculation", "调用参数不能声明计算属性")
			}
			if p.FileKind != "" {
				return problem(422, "invalid_file_property", "调用参数不能声明文件属性")
			}
		}
		if err := contracts.ValidateCallableTestCases(c); err != nil {
			return problem(422, "invalid_test_cases", err.Error())
		}
		for _, ps := range [][]contracts.Property{c.Input, c.Output} {
			for _, property := range ps {
				if property.Mapping != nil {
					return problem(422, "invalid_mapping", "函数或动作参数不能配置存储列映射")
				}
			}
		}
		if c.SideEffects != "none" && c.SideEffects != "dataWrite" && c.SideEffects != "externalWrite" {
			return problem(400, "invalid_side_effects", "必须显式声明none、dataWrite或externalWrite")
		}
		if err := canonicalDataWrite(c); err != nil {
			return err
		}
		if err := contracts.ValidateActionRecordRead(*d); err != nil {
			return problem(422, "invalid_record_read", err.Error())
		}
		if c.RecordRead != nil {
			sort.Strings(c.RecordRead.FieldIDs)
		}
		if c.FunctionID != "" && c.ArtifactRef != "" {
			return problem(422, "unsupported_runtime", "实现函数与产物引用不能同时配置")
		}
		if c.Runtime != nil {
			if c.SideEffects == "externalWrite" || c.ArtifactRef != "" || c.FunctionID != "" {
				return problem(422, "unsupported_runtime", "源码支持无副作用计算或已声明范围的事务写入，不能绑定产物、其他函数或修改外部系统")
			}
			if err := contracts.ValidateScriptRuntime(c.Runtime); err != nil {
				return problem(422, "invalid_runtime", err.Error())
			}
			for _, ps := range [][]contracts.Property{c.Input, c.Output} {
				if len(ps) > 256 {
					return problem(422, "parameter_budget", "源码输入与输出分别最多256个参数")
				}
			}
		}
	default:
		return problem(400, "invalid_kind", "未知定义类型")
	}
	return nil
}

func invalidBody() error { return problem(400, "invalid_definition", "定义正文与kind不匹配") }

func validateProperties(ps []contracts.Property, assignIDs bool) error {
	names := map[string]bool{}
	ids := map[string]bool{}
	idKeys := map[string]bool{}
	for i := range ps {
		p := &ps[i]
		if p.EnumValues != nil || p.EnumETag != "" {
			return problem(400, "derived_enum_metadata", "枚举选项和摘要由服务端解析，定义只可保存enumId")
		}
		if p.ID == "" && assignIDs {
			p.ID = contracts.NewID()
		}
		name, key, err := normalizeName(p.Name)
		if err != nil {
			return err
		}
		p.Name = name
		idKey := cases.Fold().String(norm.NFC.String(strings.TrimSpace(p.ID)))
		if p.ID == "" || len(p.ID) > 128 || ids[p.ID] || idKeys[idKey] || names[key] {
			return problem(400, "invalid_fields", "属性标识或中文名称重复/缺失")
		}
		if names[idKey] || idKeys[key] {
			return problem(400, "ambiguous_field_reference", "属性名称不能与另一属性的稳定ID重叠")
		}
		names[key] = true
		ids[p.ID] = true
		idKeys[idKey] = true
		switch p.DataType {
		case "string", "text", "longtext", "int64", "decimal", "boolean", "timestamp", "uuid":
		default:
			return problem(422, "unsupported_type", fmt.Sprintf("暂不支持属性类型%s", p.DataType))
		}
		if p.DataType == "decimal" && (p.Precision < 1 || p.Precision > 38 || p.Scale < 0 || p.Scale > p.Precision) {
			return problem(400, "invalid_decimal", "decimal精度必须为1到38且0<=scale<=precision")
		}
		if p.DataType != "decimal" && (p.Precision != 0 || p.Scale != 0) {
			return problem(400, "invalid_precision", "只有decimal可声明precision/scale")
		}
		if p.EnumID != "" && p.DataType != "string" {
			return problem(400, "invalid_enum_reference", "首批Enum编码只允许string属性")
		}
		if len(p.Default) > 0 {
			if !json.Valid(p.Default) {
				return problem(400, "invalid_default", "默认值必须为合法JSON")
			}
			if bytes.Equal(bytes.TrimSpace(p.Default), []byte("null")) && !p.Nullable {
				return problem(400, "invalid_default", "不可空属性不能使用null默认值")
			}
			if (p.DataType == "text" || p.DataType == "longtext") && !bytes.Equal(bytes.TrimSpace(p.Default), []byte("null")) {
				var value string
				limit := contracts.MaxTextBytes
				if p.DataType == "longtext" {
					limit = contracts.MaxLongTextBytes
				}
				if json.Unmarshal(p.Default, &value) != nil || len(value) > limit {
					return problem(400, "invalid_default", "文本默认值的类型或 UTF-8 字节数超限")
				}
			}
			if p.ReadOnly {
				return problem(422, "unsupported_capability", "首批不支持只读属性默认生成器")
			}
		}
	}
	return nil
}

func dependencyIDs(d contracts.Definition) []string {
	seen := map[string]bool{}
	for _, id := range lifecycleFunctions(d) {
		seen[id] = true
	}
	addProps := func(ps []contracts.Property) {
		for _, p := range ps {
			if p.EnumID != "" {
				seen[p.EnumID] = true
			}
		}
	}
	if d.Schema != nil {
		if d.Schema.BaseSchemaRef != nil {
			seen[d.Schema.BaseSchemaRef.ID] = true
		}
		addProps(d.Schema.Properties)
		for _, field := range d.Schema.Properties {
			if field.Calculation != nil && field.Calculation.Expression.Relation != nil {
				for _, step := range field.Calculation.Expression.Relation.Steps() {
					seen[step.LinkID] = true
				}
			}
		}
	}
	if d.Link != nil {
		seen[d.Link.SourceSchemaID] = true
		seen[d.Link.TargetSchemaID] = true
		if d.Link.ContextSchemaID != "" {
			seen[d.Link.ContextSchemaID] = true
		}
	}
	for _, c := range []*contracts.Callable{d.Action, d.Function} {
		if c != nil {
			addProps(c.Input)
			addProps(c.Output)
			if c.RecordRead != nil {
				seen[c.RecordRead.SchemaID] = true
			}
			for _, id := range c.TargetSchemaIDs {
				seen[id] = true
			}
			for _, item := range c.DataWrite {
				seen[item.TargetID()] = true
			}
			if c.FunctionID != "" {
				seen[c.FunctionID] = true
			}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	return ids
}

// compatibleUpdate supports display edits and separately checked safe additions.
// Endpoint, constraint and existing storage changes require migration support.
func compatibleUpdate(old, next contracts.Definition) error {
	if old.ID != next.ID || old.TenantID != next.TenantID || old.Kind != next.Kind {
		return problem(422, "unsupported_change", "定义不能改变身份或类型")
	}
	if err := validateCascadeDeleteChange(old.Link, next.Link); err != nil {
		return err
	}
	a, b := withoutDisplayMetadata(old), withoutDisplayMetadata(next)
	a.CategoryID, b.CategoryID = "", ""
	a.GroupID, b.GroupID = "", ""
	if a.Kind == contracts.KindEnum && compatibleEnumUpdate(a, b) {
		return nil
	}
	// Only tighten an existing managed composition. Data checks live parts
	// during preparation. Compare every other structural field as before.
	if a.Kind == contracts.KindLink && a.Link != nil && b.Link != nil &&
		a.Link.Composition && b.Link.Composition && !a.Link.RequiredOwner && b.Link.RequiredOwner &&
		a.Link.StorageBinding != nil && a.Link.StorageBinding.Mode == "managed" {
		a.Link.RequiredOwner = true
	}
	// Action targets are discoverable metadata. They may be updated through the
	// same draft/publication flow, which rechecks every live dependency. Callable
	// signatures, implementation modes and side effects remain locked.
	if a.Kind == contracts.KindAction && a.Action != nil && b.Action != nil {
		a.Action.TargetSchemaIDs, b.Action.TargetSchemaIDs = nil, nil
		// An inline Action may replace its code, and an unconfigured supported Action
		// may acquire code. Existing implementations cannot switch modes or drop
		// the executable source of an already active Action.
		if b.Action.Runtime != nil && a.Action.SideEffects == b.Action.SideEffects && (a.Action.SideEffects == "none" || a.Action.SideEffects == "dataWrite") && a.Action.FunctionID == "" && b.Action.FunctionID == "" && a.Action.ArtifactRef == "" && b.Action.ArtifactRef == "" {
			a.Action.Runtime, b.Action.Runtime = nil, nil
		}
	}
	// A supported Function may acquire or replace its inline implementation while
	// preserving its stable signature and write declaration. Started invocations own an
	// immutable snapshot; later invocations resolve the new current definition.
	if a.Kind == contracts.KindFunction && a.Function != nil && b.Function != nil && a.Function.SideEffects == b.Function.SideEffects && (a.Function.SideEffects == "none" || a.Function.SideEffects == "dataWrite") && a.Function.ArtifactRef == "" && b.Function.ArtifactRef == "" {
		a.Function.Runtime, b.Function.Runtime = nil, nil
	}
	// A published callable may restrict a legacy grant and rebind its existing
	// script keys, with target/operation/signature equality checked below.
	left, right := callableBody(a), callableBody(b)
	if left != nil && right != nil {
		fieldMigration := left.RecordRead != nil && right.RecordRead != nil
		// Both current and candidate grants are canonicalized by target ID.
		for i := range min(len(left.DataWrite), len(right.DataWrite)) {
			before, after := &left.DataWrite[i], &right.DataWrite[i]
			if before.SchemaID == "" || before.SchemaID != after.SchemaID || after.FieldBindings == nil {
				continue
			}
			fieldMigration = true
			for key := range after.FieldBindings {
				if before.FieldBindings != nil && before.FieldBindings[key] == "" {
					return problem(422, "migration_required", "已限定的写入声明仅可重绑或缩减原脚本字段")
				}
			}
			before.FieldBindings, after.FieldBindings = nil, nil
		}
		if left.RecordRead != nil && right.RecordRead != nil {
			if len(right.RecordRead.FieldIDs) > len(left.RecordRead.FieldIDs) {
				return problem(422, "migration_required", "记录读取字段迁移仅支持替换或缩减原字段集")
			}
			left.RecordRead.FieldIDs, right.RecordRead.FieldIDs = nil, nil
		}
		// Bound actions migrate one at a time to a published replacement
		// Function. Publication checks its complete signature and grant.
		if a.Kind == contracts.KindAction && left.FunctionID != "" && right.FunctionID != "" &&
			fieldMigration {
			left.FunctionID, right.FunctionID = "", ""
		}
	}
	// A record lifecycle is runtime configuration, not a storage structure, so
	// stage and transition edits need no DDL. Data reports a current stage that
	// disappeared from the definition as unknown and refuses further transitions
	// from it, so a publication never silently moves an existing record.
	if a.Schema != nil && b.Schema != nil {
		if err := contracts.ValidateQualityRules(next.Schema, false); err != nil {
			return problem(422, "invalid_quality_rule", err.Error())
		}
		if err := preservePublishedApprovals(a.Schema.Lifecycle, b.Schema.Lifecycle); err != nil {
			return err
		}
		a.Schema.Lifecycle, b.Schema.Lifecycle = nil, nil
		// Quality rules are current runtime policy, not physical columns or indexes.
		a.Schema.QualityRules, b.Schema.QualityRules = nil, nil
	}
	if !reflect.DeepEqual(a, b) {
		if _, err := contracts.ValidateSchemaAddition(a, b); err == nil {
			return nil
		}
		if _, err := contracts.ValidateSchemaAlteration(old, next); err == nil {
			return nil
		}
		if compatibleLinkBindingAddition(a, b) {
			return nil
		}
		if compatibleMappedAddition(a, b) {
			return nil
		}
		return problem(422, "migration_required", "首批只开放名称、描述和标签等展示变更；结构变化需要迁移能力")
	}
	return nil
}

func withoutDisplayMetadata(d contracts.Definition) contracts.Definition {
	// Copy the wire object before clearing display fields so the caller's
	// current/draft pointers remain untouched.
	raw, _ := json.Marshal(d)
	var copied contracts.Definition
	_ = json.Unmarshal(raw, &copied)
	copied.Name, copied.Description = "", ""
	clearProperties := func(ps []contracts.Property) {
		for i := range ps {
			ps[i].Name = ""
		}
	}
	if copied.Schema != nil {
		copied.Schema.Tags, copied.Schema.PanoramaLayer = nil, ""
		clearProperties(copied.Schema.Properties)
		for i := range copied.Schema.Properties {
			copied.Schema.Properties[i].Deprecated = false
			copied.Schema.Properties[i] = contracts.WithoutVirtualOperands(copied.Schema.Properties[i])
		}
		for i := range copied.Schema.Indexes {
			copied.Schema.Indexes[i].Name = ""
		}
	}
	if copied.Enum != nil {
		for i := range copied.Enum.Values {
			copied.Enum.Values[i].Label = ""
		}
	}
	if copied.Link != nil {
		copied.Link.ForwardName, copied.Link.ReverseName = "", ""
	}
	for _, c := range []*contracts.Callable{copied.Action, copied.Function} {
		if c != nil {
			clearProperties(c.Input)
			clearProperties(c.Output)
			c.TestCases = nil
		}
	}
	return copied
}
