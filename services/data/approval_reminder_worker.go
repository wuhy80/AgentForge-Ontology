package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func RunApprovalReminderWorker(ctx context.Context, cfg Config) {
	if cfg.Engine == nil {
		return
	}
	h := &handler{cfg: cfg, client: cfg.HTTPClient}
	if h.client == nil {
		h.client = http.DefaultClient
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := h.autoApprovalReminderBatch(ctx); err != nil && ctx.Err() == nil {
				log.Printf("approval reminder batch failed: %T", err)
			}
		}
	}
}

const reminderJobScope = "tenant_id=? AND schema_id=? AND entity_id=? AND approval_id=?"

type autoReminderItem struct {
	tenant, schema, record, id, actor string
	revision                          int64
}

func (h *handler) approvalReminderNextSQL() string {
	if h.platformPostgres() {
		return "statement_timestamp()+CAST(? AS integer)*INTERVAL '1 minute'"
	}
	return "TIMESTAMPADD(MINUTE,?,UTC_TIMESTAMP(6))"
}

func (h *handler) autoApprovalReminderBatch(ctx context.Context) error {
	rows, err := h.cfg.Engine.DB().QueryContext(ctx, `SELECT j.tenant_id,j.schema_id,j.entity_id,j.approval_id,a.submitted_by,j.revision
 FROM af_data_approval_reminder_jobs j JOIN af_data_record_approvals a ON a.tenant_id=j.tenant_id AND a.schema_id=j.schema_id AND a.entity_id=j.entity_id AND a.id=j.approval_id
 WHERE j.state='active' AND j.next_at<=`+h.platformNow()+` ORDER BY j.next_at,j.tenant_id,j.schema_id,j.entity_id,j.approval_id LIMIT 16`)
	if err != nil {
		return err
	}
	var batch []autoReminderItem
	for rows.Next() {
		var item autoReminderItem
		if err = rows.Scan(&item.tenant, &item.schema, &item.record, &item.id, &item.actor, &item.revision); err != nil {
			rows.Close()
			return err
		}
		batch = append(batch, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, item := range batch {
		run, cancel := context.WithTimeout(ctx, 10*time.Second)
		retry, err := h.autoApprovalReminder(run, item)
		cancel()
		if err == nil {
			continue
		}
		code, state := "delivery_failed", "active"
		var failure *apiError
		if errors.As(err, &failure) {
			switch failure.status {
			case 401, 403:
				code = "authorization_denied"
			case 404:
				code = "record_unavailable"
			case 429:
				code = ""
			default:
				code = "delivery_failed"
			}
			if failure.code == "lifecycle_approval_changed" || failure.code == "approval_resolved" {
				state = "completed"
				code = ""
			}
		}
		if retry <= 0 {
			retry = 300
		}
		retryAt := "TIMESTAMPADD(SECOND,?,UTC_TIMESTAMP(6))"
		if h.platformPostgres() {
			retryAt = "statement_timestamp()+CAST(? AS bigint)*INTERVAL '1 second'"
		}
		update := "UPDATE af_data_approval_reminder_jobs SET state=CASE WHEN ends_at<=" + h.platformNow() + " THEN 'expired' ELSE ? END,last_failure=?,next_at=" + retryAt + ",revision=revision+1 WHERE " + reminderJobScope + " AND state='active' AND revision=?"
		_, updateErr := h.cfg.Engine.DB().ExecContext(ctx, h.platformBind(update), state, code, retry, item.tenant, item.schema, item.record, item.id, item.revision)
		if updateErr != nil {
			return updateErr
		}
	}
	return nil
}

func (h *handler) autoApprovalReminder(ctx context.Context, item autoReminderItem) (int64, error) {
	p := c.Principal{TenantID: item.tenant, Subject: item.actor, ExpiresAt: time.Now().Add(time.Minute).Unix()}
	var retry int64
	err := h.withReplyTarget(ctx, p, inboxReply{SchemaID: item.schema, RecordID: item.record}, true, func(tx *sql.Tx, _ c.Decision, d c.Definition) error {
		var state, key string
		var revision int64
		var sent, limit, every int
		var next, ends, now time.Time
		err := tx.QueryRowContext(ctx, h.platformBind("SELECT state,request_key,revision,sent,max_sends,interval_minutes,next_at,ends_at,"+h.platformNow()+" FROM af_data_approval_reminder_jobs WHERE "+reminderJobScope+" FOR UPDATE"), item.tenant, item.schema, item.record, item.id).Scan(&state, &key, &revision, &sent, &limit, &every, &next, &ends, &now)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if state != "active" || revision != item.revision || now.Before(next) {
			return nil
		}
		if !now.Before(ends) {
			_, err = tx.ExecContext(ctx, h.platformBind("UPDATE af_data_approval_reminder_jobs SET state='expired',revision=revision+1 WHERE "+reminderJobScope), item.tenant, item.schema, item.record, item.id)
			return err
		}
		var owner, submitter, raw string
		if err = tx.QueryRowContext(ctx, h.platformBind("SELECT assignee,submitted_by,state,lifecycle_binding FROM af_data_record_approvals WHERE "+commentScope+" AND id=? FOR UPDATE"), item.tenant, item.schema, item.record, item.id).Scan(&owner, &submitter, &state, &raw); err != nil {
			return err
		}
		if submitter != item.actor || state != "pending" {
			return problem(409, "approval_resolved", "审批已经结束")
		}
		var binding stageApprovalBinding
		if err = json.Unmarshal([]byte(raw), &binding); err != nil {
			return err
		}
		stage, _, _, err := readManagedLifecycleStage(ctx, tx, item.tenant, item.schema, item.record, h.platformPostgres())
		if err != nil {
			return err
		}
		if d.Schema.Lifecycle == nil {
			return problem(409, "lifecycle_approval_changed", "审批流程已改变")
		}
		current := lifecycleApprovalFor(d.Schema.Lifecycle, stage)
		if stage != binding.StageID || current == nil || !current.SameRouting(binding.LifecycleApproval) {
			return problem(409, "lifecycle_approval_changed", "审批流程已改变")
		}
		if err = h.checkApprovalRecordAccess(ctx, tx, item.tenant, item.actor, d, item.record); err != nil {
			return err
		}
		_, retry, err = h.deliverApprovalReminder(ctx, tx, p, d, item.record, item.id, owner, binding, key, digest([]string{"automatic", key}))
		if err != nil {
			return err
		}
		state = "active"
		if sent+1 >= limit {
			state = "completed"
		}
		_, err = tx.ExecContext(ctx, h.platformBind("UPDATE af_data_approval_reminder_jobs SET state=?,sent=sent+1,request_key=?,next_at="+h.approvalReminderNextSQL()+",last_failure='',revision=revision+1 WHERE "+reminderJobScope), state, c.NewID(), every, item.tenant, item.schema, item.record, item.id)
		return err
	})
	return retry, err
}

func (h *handler) stopAutoApprovalReminders(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	schema, record, id := r.PathValue("schemaId"), r.PathValue("entityId"), r.PathValue("approvalId")
	if !uuidPattern.MatchString(schema) || !uuidPattern.MatchString(record) || !uuidPattern.MatchString(id) {
		writeError(w, problem(404, "not_found", "审批不可访问"))
		return
	}
	if r.Header.Get("If-Match") == "" {
		writeError(w, problem(428, "precondition_required", "停止催办需要当前任务ETag"))
		return
	}
	err = h.withReplyTarget(r.Context(), p, inboxReply{SchemaID: schema, RecordID: record}, true, func(tx *sql.Tx, _ c.Decision, d c.Definition) error {
		var owner, submitter, state string
		var revision int64
		if err := tx.QueryRowContext(r.Context(), h.platformBind("SELECT assignee,submitted_by,state,revision FROM af_data_record_approvals WHERE "+commentScope+" AND id=?"), p.TenantID, schema, record, id).Scan(&owner, &submitter, &state, &revision); err != nil {
			if err == sql.ErrNoRows {
				return problem(404, "not_found", "审批不可访问")
			}
			return err
		}
		if submitter != p.Subject {
			return problem(404, "not_found", "仅提交人可停止自动催办")
		}
		if r.Header.Get("If-Match") != `"`+approvalETag(p.TenantID, schema, record, id, owner, state, revision)+`"` {
			return problem(412, "precondition_failed", "待办已改变，请重新读取")
		}
		if err := h.checkApprovalRecordAccess(r.Context(), tx, p.TenantID, p.Subject, d, record); err != nil {
			return err
		}
		_, err := tx.ExecContext(r.Context(), h.platformBind("UPDATE af_data_approval_reminder_jobs SET state='stopped',last_failure='',revision=revision+1 WHERE "+reminderJobScope+" AND state='active'"), p.TenantID, schema, record, id)
		if err != nil {
			return err
		}
		return h.checkApprovalRecordAccess(r.Context(), tx, p.TenantID, p.Subject, d, record)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(204)
}
