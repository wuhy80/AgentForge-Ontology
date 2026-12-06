package data

import (
	"context"
	"database/sql"
	"encoding/json"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) pauseCSVImport(ctx context.Context, p c.Principal, id string, input c.CSVImportPause) (c.CSVImportStatus, error) {
	var job c.CSVImportStatus
	owner := []any{p.TenantID, p.Subject, id}
	err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		job, err = readCSVImport(tx.QueryRowContext(ctx, csvImportStatusSQL+" FOR UPDATE", owner...))
		if err != nil {
			return err
		}
		var schema, etag, fingerprint, pending string
		var target []byte
		var expired bool
		err = tx.QueryRowContext(ctx, `SELECT schema_id,schema_etag,fingerprint,mapped_target,mapped_pending,expires_at<=UTC_TIMESTAMP(6)
 FROM af_data_csv_imports WHERE tenant_id=? AND subject_id=? AND id=?`, owner...).Scan(&schema, &etag, &fingerprint, &target, &pending, &expired)
		if err != nil {
			return err
		}
		if expired {
			return problem(409, "invalid_import_state", "导入任务已到期")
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
				job.Status = "pausing"
			}
		case !input.Paused && job.Status == "paused":
			if err := h.checkCSVImportContinuation(ctx, tx, p, schema, etag, fingerprint, target); err != nil {
				return err
			}
			job.Status = "queued"
		default:
			return problem(409, "invalid_import_state", "当前任务状态无法执行此操作")
		}
		res, err := tx.ExecContext(ctx, `UPDATE af_data_csv_imports SET status=?,control_revision=control_revision+1,retry_at=UTC_TIMESTAMP(6)
 WHERE tenant_id=? AND subject_id=? AND id=? AND expires_at>UTC_TIMESTAMP(6)`, append([]any{job.Status}, owner...)...)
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

func (h *handler) checkCSVImportContinuation(ctx context.Context, tx *sql.Tx, p c.Principal, schema, etag, fingerprint string, targetJSON []byte) error {
	if err := h.checkCSVImportSession(ctx, p, fingerprint); err != nil {
		return err
	}
	target, err := h.checkCSVImportTarget(ctx, tx, p, schema, etag)
	if err != nil || target == nil && len(targetJSON) == 0 {
		return err
	}
	var original mappedCSVTarget
	if target == nil || json.Unmarshal(targetJSON, &original) != nil || *target != original {
		return problem(409, "source_changed", "导入来源身份已改变")
	}
	return nil
}
