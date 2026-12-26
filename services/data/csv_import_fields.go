package data

import (
	"context"
	"database/sql"
	"encoding/json"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) replaceCSVImportField(ctx context.Context, p c.Principal, id string, input c.CSVImportFieldReplacement) (c.CSVImportStatus, error) {
	var job c.CSVImportStatus
	if !uuidPattern.MatchString(input.SchemaID) || !uuidPattern.MatchString(input.FromFieldID) || !uuidPattern.MatchString(input.ToFieldID) ||
		input.FromFieldID == input.ToFieldID || input.SchemaETag == "" || input.Revision == nil || input.ControlRevision == nil {
		return job, problem(422, "invalid_import_binding", "请选择当前模型、两个不同的稳定字段并提供任务修订号")
	}
	now := h.platformNow()
	err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		owner := []any{p.TenantID, p.Subject, id}
		var err error
		job, err = readCSVImport(tx.QueryRowContext(ctx, h.platformBind(csvImportStatusSQL+" FOR UPDATE"), owner...))
		if err != nil {
			return err
		}
		if job.Status != "paused" || job.Revision != *input.Revision || job.ControlRevision != *input.ControlRevision || job.Revision >= 100 {
			return problem(409, "invalid_import_state", "只能迁移当前修订的已暂停任务")
		}
		var schema, etag, fingerprint string
		var raw, planRaw []byte
		lookup := `SELECT schema_id,schema_etag,fingerprint,chunk_data,mapped_target FROM af_data_csv_imports
 WHERE tenant_id=? AND subject_id=? AND id=? AND expires_at>` + now + " AND mapped_pending=''"
		err = tx.QueryRowContext(ctx, h.platformBind(lookup), owner...).Scan(&schema, &etag, &fingerprint, &raw, &planRaw)
		if err == sql.ErrNoRows {
			return problem(409, "invalid_import_state", "任务已到期或仍有待确认的来源回执")
		}
		if err != nil {
			return err
		}
		if err := h.checkCSVImportSession(ctx, p, fingerprint); err != nil {
			return err
		}
		decision, err := h.authorize(ctx, p, "instance.create", input.SchemaID)
		if err != nil {
			return err
		}
		if !fieldAllowed(decision.WriteFields, input.FromFieldID) || !fieldAllowed(decision.WriteFields, input.ToFieldID) {
			return problem(403, "forbidden_field", "没有相关字段的写入权限")
		}
		current, err := h.current(ctx, p.TenantID, input.SchemaID)
		if err != nil {
			return err
		}
		s := current.Definition.Schema
		if current.Definition.ID != input.SchemaID || current.ETag != input.SchemaETag || s == nil || s.Abstract || s.StorageBinding != nil || s.StorageLayout != "single" || s.Mode != "schema_2_db" {
			return problem(409, "invalid_import_schema", "字段迁移需要当前托管单表")
		}
		if h.platformPostgres() {
			if err := validatePostgresMutation(current.Definition); err != nil {
				return err
			}
		}
		if err := h.gate(ctx, tx, p, current); err != nil {
			return err
		}
		from, fromOK := findProperty(s, input.FromFieldID)
		to, toOK := findProperty(s, input.ToFieldID)
		if !fromOK || !toOK || from.ID != input.FromFieldID || to.ID != input.ToFieldID || to.Deprecated || from.ReadOnly || to.ReadOnly ||
			from.FileKind != "" || to.FileKind != "" || from.DataType != to.DataType || from.Precision != to.Precision || from.Scale != to.Scale || from.EnumID != to.EnumID {
			return problem(422, "incompatible_import_field", "请选择类型、精度和枚举相同的可写普通字段")
		}
		var chunks [][]c.TransactionOperation
		var plan csvTargetPlan
		if json.Unmarshal(raw, &chunks) != nil || len(chunks) != job.Total || job.Completed < 0 || job.Completed >= job.Total ||
			(len(planRaw) > 0 && json.Unmarshal(planRaw, &plan) != nil) || (plan.Chunks != nil && len(plan.Chunks) != job.Total) {
			return problem(409, "invalid_import_state", "无法核对持久导入块")
		}
		changed := false
		for i := job.Completed; i < len(chunks); i++ {
			target, err := csvTargetAt(planRaw, i, schema, etag)
			if err != nil {
				return err
			}
			if target.Mapped != nil && len(target.Links) != 0 {
				return problem(422, "import_links_unsupported", "来源映射导入暂不支持附带托管关系")
			}
			// A mixed plan can contain other mapped models. Keep their source
			// identities and rows intact, and never rebind a mapped chunk.
			if target.SchemaID != input.SchemaID {
				continue
			}
			if target.Mapped != nil || validateCSVChunk(target.SchemaID, target.ETag, chunks[i]) != nil {
				return problem(409, "invalid_import_state", "导入块的目标绑定已改变")
			}
			for j := range chunks[i] {
				item := &chunks[i][j]
				values, err := normalizeMutationValues(s, item.Values)
				if err != nil {
					return err
				}
				if target.ETag != current.ETag {
					for key := range item.Values {
						if _, stable := values[key]; !stable {
							return problem(409, "import_binding_changed", "跨模型摘要迁移只接受原来按稳定字段 ID 保存的行")
						}
					}
				}
				if value, ok := values[from.ID]; ok {
					if _, conflict := values[to.ID]; conflict {
						return problem(422, "import_field_conflict", "未提交行已包含目标字段")
					}
					delete(values, from.ID)
					values[to.ID] = value
					changed = true
				}
				if _, err := buildValues(s, values, nil, decision.WriteFields, true); err != nil {
					return err
				}
				item.Values, item.SchemaETag = values, current.ETag
			}
			if plan.Chunks != nil {
				plan.Chunks[i].ETag = current.ETag
			}
		}
		if !changed {
			return problem(422, "unused_import_field", "剩余导入块中没有该来源字段")
		}
		if plan.Chunks != nil {
			planRaw, err = json.Marshal(plan)
			if err != nil {
				return err
			}
		}
		if schema == input.SchemaID {
			etag = current.ETag
		}
		raw, err = json.Marshal(chunks)
		if err != nil {
			return err
		}
		if err := checkCSVFieldReplacementBudget(raw, planRaw); err != nil {
			return err
		}
		if err := h.recheck(ctx, p, "instance.create", input.SchemaID, decision); err != nil {
			return err
		}
		update := `UPDATE af_data_csv_imports SET chunk_data=?,mapped_target=?,schema_etag=?,revision=revision+1,control_revision=control_revision+1
 WHERE tenant_id=? AND subject_id=? AND id=? AND expires_at>` + now
		result, err := tx.ExecContext(ctx, h.platformBind(update), raw, planRaw, etag, p.TenantID, p.Subject, id)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return problem(409, "invalid_import_state", "导入任务已到期")
		}
		job.Revision++
		job.ControlRevision++
		return nil
	})
	return job, err
}

func checkCSVFieldReplacementBudget(raw, planRaw []byte) error {
	if len(raw)+len(planRaw) > c.MaxDataRequestBytes-1024 {
		return problem(413, "request_too_large", "迁移后的导入数据超出预算")
	}
	return nil
}
