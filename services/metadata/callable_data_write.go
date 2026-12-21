package metadata

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func canonicalDataWrite(body *c.Callable) error {
	if body.SideEffects != "dataWrite" {
		if len(body.DataWrite) != 0 {
			return problem(422, "invalid_data_write", "仅dataWrite定义允许声明业务写入范围")
		}
		body.DataWrite = nil
		return nil
	}
	if len(body.DataWrite) == 0 || len(body.DataWrite) > 32 {
		return problem(422, "invalid_data_write", "业务写入须声明1到32个不同的对象或关系及操作")
	}
	seen := map[string]bool{}
	for i := range body.DataWrite {
		item := &body.DataWrite[i]
		if !item.ValidFieldBindings() {
			return problem(422, "invalid_data_write", "字段绑定须声明 1 至 64 个不同的对象字段")
		}
		id := item.TargetID()
		if (item.SchemaID == "") == (item.LinkID == "") || len(id) > 128 || !utf8.ValidString(id) || strings.TrimSpace(id) != id || strings.IndexFunc(id, unicode.IsControl) >= 0 || seen[strings.ToLower(id)] {
			return problem(422, "invalid_data_write", "每项写入须声明一个有效且不重复的对象或关系标识")
		}
		seen[strings.ToLower(id)] = true
		operations := map[string]bool{}
		if len(item.Operations) == 0 || len(item.Operations) > 4 {
			return problem(422, "invalid_data_write", "每个目标须声明至少一种基本写操作")
		}
		for _, operation := range item.Operations {
			if !item.Allows(operation) || operations[operation] {
				return problem(422, "invalid_data_write", "对象允许创建、更新、删除和创建或更新，托管关系允许创建和删除，操作不能重复")
			}
			operations[operation] = true
		}
		sort.Strings(item.Operations)
	}
	sort.Slice(body.DataWrite, func(i, j int) bool { return body.DataWrite[i].TargetID() < body.DataWrite[j].TargetID() })
	return nil
}

func dataWriteCapabilitiesEqual(a, b []c.DataWriteCapability) bool {
	normalize := func(items []c.DataWriteCapability) []c.DataWriteCapability {
		out := make([]c.DataWriteCapability, len(items))
		for i, item := range items {
			out[i] = c.DataWriteCapability{SchemaID: item.SchemaID, LinkID: item.LinkID, FieldBindings: item.FieldBindings, Operations: append([]string(nil), item.Operations...)}
			sort.Strings(out[i].Operations)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].TargetID() < out[j].TargetID() })
		return out
	}
	return reflect.DeepEqual(normalize(a), normalize(b))
}

func validateDataWriteSchema(d, target c.Definition, id string) error {
	if target.ID != id || target.TenantID != d.TenantID || target.Kind != c.KindSchema || target.Schema == nil {
		return problem(422, "invalid_data_write_reference", "业务写入范围必须引用同租户已生效的Schema稳定标识")
	}
	return nil
}

func validateDataWriteTarget(d, target c.Definition, item c.DataWriteCapability, previous *c.Callable) error {
	if item.LinkID == "" {
		if err := validateDataWriteSchema(d, target, item.SchemaID); err != nil {
			return err
		}
		if item.FieldBindings == nil {
			return nil
		}
		fields := make(map[string]c.Property, len(target.Schema.Properties))
		for _, field := range target.Schema.Properties {
			fields[field.ID] = field
		}
		var prior map[string]string
		if previous != nil {
			for _, grant := range previous.DataWrite {
				if grant.SchemaID == item.SchemaID {
					prior = grant.FieldBindings
					break
				}
			}
		}
		for source, id := range item.FieldBindings {
			field, ok := fields[id]
			if !ok || field.Deprecated || field.ReadOnly || field.Calculation != nil {
				return problem(422, "invalid_data_write_reference", "绑定目标须是当前可写字段")
			}
			baseline := source
			if prior[source] != "" {
				baseline = prior[source]
			}
			if old, exists := fields[baseline]; exists && (field.DataType != old.DataType || field.EnumID != old.EnumID || field.FileKind != old.FileKind || field.Precision != old.Precision || field.Scale != old.Scale) {
				return problem(422, "invalid_data_write_reference", "替换字段须具有相同的数据类型、枚举及精度")
			}
		}
		return nil
	}
	if target.ID != item.LinkID || target.TenantID != d.TenantID || target.Kind != c.KindLink ||
		target.Link == nil || target.Link.ContextSchemaID != "" || target.Link.StorageBinding == nil || target.Link.StorageBinding.Mode != "managed" {
		return problem(422, "invalid_data_write_reference", "写入关系须引用同租户已生效且无需实例上下文的托管 Link")
	}
	return nil
}

func validateDataWriteReferences(ctx context.Context, tx *metadataTx, d c.Definition, current sql.NullString) error {
	var previous *c.Callable
	if current.Valid && callableBody(d) != nil {
		old, err := parseDefinition(current)
		if err != nil {
			return err
		}
		previous = callableBody(old)
	}
	for _, body := range []*c.Callable{d.Action, d.Function} {
		if body == nil {
			continue
		}
		for _, item := range body.DataWrite {
			var raw sql.NullString
			err := tx.QueryRowContext(ctx, "SELECT current_json FROM af_meta_definitions WHERE tenant_id=? AND id=? AND status='active' AND current_json IS NOT NULL", d.TenantID, item.TargetID()).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				return problem(422, "invalid_data_write_reference", "业务写入范围必须引用同租户已生效的对象或托管关系稳定标识")
			}
			if err != nil {
				return err
			}
			target, err := parseDefinition(raw)
			if err != nil {
				return err
			}
			if err := validateDataWriteTarget(d, target, item, previous); err != nil {
				return err
			}
		}
	}
	return nil
}
