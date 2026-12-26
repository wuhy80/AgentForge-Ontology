package data

import (
	"context"
	"database/sql"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) pauseCSVImport(ctx context.Context, p c.Principal, id string, input c.CSVImportPause) (c.CSVImportStatus, error) {
	var job c.CSVImportStatus
	owner := []any{p.TenantID, p.Subject, id}
	now := h.platformNow()
	err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		job, err = readCSVImport(tx.QueryRowContext(ctx, h.platformBind(csvImportStatusSQL+" FOR UPDATE"), owner...))
		if err != nil {
			return err
		}
		var schema, etag, fingerprint, pending string
		var target []byte
		var expired bool
		lookup := "SELECT schema_id,schema_etag,fingerprint,mapped_target,mapped_pending,expires_at<=" + now +
			" FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?"
		err = tx.QueryRowContext(ctx, h.platformBind(lookup), owner...).Scan(&schema, &etag, &fingerprint, &target, &pending, &expired)
		if err != nil {
			return err
		}
		if expired {
			return problem(409, "invalid_import_state", "导入任务已到期")
		}
		if pending != "" && job.Status == "paused" {
			return problem(409, "invalid_import_state", "仍有待确认的来源回执")
		}
		atTarget := input.Paused && (job.Status == "paused" || job.Status == "pausing") || !input.Paused && job.Status == "queued"
		// The immediately preceding command may have committed with its response lost.
		if atTarget && (input.ControlRevision == job.ControlRevision || input.ControlRevision == job.ControlRevision-1) {
			return nil
		}
		if input.ControlRevision != job.ControlRevision {
			return problem(409, "invalid_import_state", "导入任务控制状态已变化，请刷新后重试")
		}
		switch {
		case input.Paused && job.Status == "queued":
			job.Status = "paused"
			if pending != "" {
				// Only the worker can settle the original receipt and advance
				// the checkpoint, even if the submitting session has expired.
				job.Status = "pausing"
			}
		case !input.Paused && job.Status == "paused":
			selected, err := csvTargetAt(target, job.Completed, schema, etag)
			if err != nil {
				return err
			}
			if err := h.checkCSVImportContinuation(ctx, tx, p, selected, fingerprint); err != nil {
				return err
			}
			job.Status = "queued"
		default:
			return problem(409, "invalid_import_state", "当前任务状态无法执行此操作")
		}
		update := "UPDATE af_data_csv_imports SET status=?,control_revision=control_revision+1,retry_at=" + now +
			" WHERE tenant_id=? AND subject_id=? AND id=? AND expires_at>" + now
		res, err := tx.ExecContext(ctx, h.platformBind(update), append([]any{job.Status}, owner...)...)
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return problem(409, "invalid_import_state", "导入任务已到期")
		}
		job.ControlRevision++
		return nil
	})
	return job, err
}

func (h *handler) checkCSVImportContinuation(ctx context.Context, tx *sql.Tx, p c.Principal, selected csvChunkTarget, fingerprint string) error {
	if err := h.checkCSVImportSession(ctx, p, fingerprint); err != nil {
		return err
	}
	if selected.Mapped != nil && len(selected.Links) != 0 {
		return problem(422, "import_links_unsupported", "来源映射导入暂不支持附带托管关系")
	}
	target, err := h.checkCSVImportTarget(ctx, tx, p, selected.SchemaID, selected.ETag)
	if err != nil || target == nil && selected.Mapped == nil {
		return err
	}
	if target == nil || selected.Mapped == nil || *target != *selected.Mapped {
		return problem(409, "source_changed", "导入来源身份已改变")
	}
	return nil
}
