package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const approvalReminderInterval = 5 * time.Minute

func (h *handler) remindApproval(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	target := inboxReply{SchemaID: r.PathValue("schemaId"), RecordID: r.PathValue("entityId")}
	id := r.PathValue("approvalId")
	if !uuidPattern.MatchString(target.SchemaID) || !uuidPattern.MatchString(target.RecordID) || !uuidPattern.MatchString(id) {
		writeError(w, problem(404, "not_found", "审批不可访问"))
		return
	}
	var input c.ApprovalReminderRequest
	r.Body = http.MaxBytesReader(w, r.Body, 2<<10)
	if err = decode(w, r, &input); err != nil {
		writeError(w, err)
		return
	}
	input.IdempotencyKey = strings.ToLower(input.IdempotencyKey)
	if !uuidPattern.MatchString(input.IdempotencyKey) {
		writeError(w, problem(422, "invalid_reminder", "催办需要UUID幂等键"))
		return
	}
	match := r.Header.Get("If-Match")
	if match == "" {
		writeError(w, problem(428, "precondition_required", "催办需要当前待办的强ETag"))
		return
	}
	var out c.ApprovalReminderResult
	var retryAfter int64
	err = h.withReplyTarget(r.Context(), p, target, true, func(tx *sql.Tx, _ c.Decision, d c.Definition) error {
		ctx := r.Context()
		if err := h.checkApprovalRecordAccess(ctx, tx, p.TenantID, p.Subject, d, target.RecordID); err != nil {
			return err
		}
		var assignee, submitter, state string
		var raw sql.NullString
		var revision int64
		err := tx.QueryRowContext(ctx, h.platformBind("SELECT assignee,submitted_by,state,lifecycle_binding,revision FROM af_data_record_approvals WHERE "+commentScope+" AND id=? FOR UPDATE"), p.TenantID, d.ID, target.RecordID, id).Scan(&assignee, &submitter, &state, &raw, &revision)
		if err == sql.ErrNoRows || (err == nil && submitter != p.Subject) {
			return problem(404, "not_found", "仅提交人可催办此审批")
		}
		if err != nil {
			return err
		}
		hash := digest([]string{input.IdempotencyKey, match})
		var oldHash, noticeID string
		var at time.Time
		err = tx.QueryRowContext(ctx, h.platformBind("SELECT request_hash,notice_id,created_at FROM af_data_approval_reminders WHERE "+commentScope+" AND approval_id=? AND id=?"), p.TenantID, d.ID, target.RecordID, id, input.IdempotencyKey).Scan(&oldHash, &noticeID, &at)
		if err == nil {
			if oldHash != hash {
				return problem(409, "idempotency_conflict", "此幂等键已用于其他催办请求")
			}
			out = approvalReminderResult(id, noticeID, at)
			return h.checkApprovalRecordAccess(ctx, tx, p.TenantID, p.Subject, d, target.RecordID)
		}
		if err != sql.ErrNoRows {
			return err
		}
		if state != "pending" {
			return problem(409, "approval_resolved", "审批已经处理，无需催办")
		}
		if match != strconv.Quote(approvalETag(p.TenantID, d.ID, target.RecordID, id, assignee, state, revision)) {
			return problem(412, "precondition_failed", "待办已改变，请重新读取")
		}
		var binding stageApprovalBinding
		if !raw.Valid || json.Unmarshal([]byte(raw.String), &binding) != nil {
			return problem(422, "reminder_unsupported", "仅支持阶段审批催办")
		}
		stage, _, _, err := readManagedLifecycleStage(ctx, tx, p.TenantID, d.ID, target.RecordID, h.platformPostgres())
		if err != nil {
			return err
		}
		if d.Schema.Lifecycle == nil || stage != binding.StageID {
			return problem(409, "lifecycle_approval_changed", "审批阶段已改变")
		}
		current := lifecycleApprovalFor(d.Schema.Lifecycle, stage)
		if current == nil || !current.SameRouting(binding.LifecycleApproval) {
			return problem(409, "lifecycle_approval_changed", "审批流程已改变")
		}
		out, retryAfter, err = h.deliverApprovalReminder(ctx, tx, p, d, target.RecordID, id, assignee, binding, input.IdempotencyKey, hash)
		return err
	})
	if err != nil {
		if retryAfter > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(retryAfter, 10))
		}
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, out)
}

func (h *handler) deliverApprovalReminder(ctx context.Context, tx *sql.Tx, p c.Principal, d c.Definition, record, id, assignee string, binding stageApprovalBinding, key, hash string) (c.ApprovalReminderResult, int64, error) {
	var out c.ApprovalReminderResult
	var at time.Time
	var last sql.NullTime
	query := "SELECT " + h.platformNow() + ",MAX(created_at) FROM af_data_approval_reminders WHERE " + commentScope + " AND approval_id=?"
	if err := tx.QueryRowContext(ctx, h.platformBind(query), p.TenantID, d.ID, record, id).Scan(&at, &last); err != nil {
		return out, 0, err
	}
	if last.Valid {
		if wait := last.Time.Add(approvalReminderInterval).Sub(at); wait > 0 {
			return out, int64((wait + time.Second - 1) / time.Second), problem(429, "approval_reminder_cooldown", "同一待办每5分钟可催办一次")
		}
	}
	recipient := assignee
	if binding.delegateActive(at) {
		recipient = binding.Delegation.Subject
	}
	if err := h.checkApprovalVote(ctx, tx, p.TenantID, d, record, binding, assignee, recipient); err != nil {
		return out, 0, err
	}
	notice := c.NewID()
	if _, err := tx.ExecContext(ctx, h.platformBind("INSERT INTO af_data_approval_reminders (tenant_id,schema_id,entity_id,approval_id,id,actor,assignee,notice_id,request_hash,created_at) VALUES (?,?,?,?,?,?,?,?,?,?)"), p.TenantID, d.ID, record, id, key, p.Subject, recipient, notice, hash, at); err != nil {
		return out, 0, err
	}
	if _, err := tx.ExecContext(ctx, h.platformBind("INSERT INTO af_data_record_notices (tenant_id,subject_id,id,schema_id,entity_id,created_at,kind) VALUES (?,?,?,?,?,?,?)"), p.TenantID, recipient, notice, d.ID, record, at, approvalReminderNoticeKind); err != nil {
		return out, 0, err
	}
	if err := h.checkApprovalVote(ctx, tx, p.TenantID, d, record, binding, assignee, recipient); err != nil {
		return out, 0, err
	}
	if err := h.checkApprovalRecordAccess(ctx, tx, p.TenantID, p.Subject, d, record); err != nil {
		return out, 0, err
	}
	if recipient != assignee {
		if err := checkDelegationTime(ctx, tx, binding, h.platformPostgres()); err != nil {
			return out, 0, err
		}
	}
	return approvalReminderResult(id, notice, at), 0, nil
}

func approvalReminderResult(approval, id string, at time.Time) c.ApprovalReminderResult {
	return c.ApprovalReminderResult{ID: id, ApprovalID: approval, At: at.UTC().Format(time.RFC3339Nano), NextAllowedAt: at.Add(approvalReminderInterval).UTC().Format(time.RFC3339Nano)}
}
