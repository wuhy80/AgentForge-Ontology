package data

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func approvalETag(tenant, schema, record, id, assignee, state string, revision int64) string {
	return digest([]any{tenant, schema, record, id, assignee, state, revision})
}

// The transfer log and stage view both allow past participants to see their task.
const approvalHistoryParticipantSQL = `(EXISTS(SELECT 1 FROM af_data_approval_transfers e
	WHERE e.tenant_id=a.tenant_id AND e.schema_id=a.schema_id AND e.entity_id=a.entity_id AND e.approval_id=a.id
	AND (e.actor=? OR e.from_assignee=? OR e.to_assignee=?))
	OR EXISTS(SELECT 1 FROM af_data_approval_delegations e
	WHERE e.tenant_id=a.tenant_id AND e.schema_id=a.schema_id AND e.entity_id=a.entity_id AND e.approval_id=a.id
	AND e.delegate_id=?))`

func (h *handler) transferApproval(w http.ResponseWriter, r *http.Request) {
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
	var input c.ApprovalTransferRequest
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err = decode(w, r, &input); err != nil {
		writeError(w, err)
		return
	}
	input.Note = strings.TrimSpace(input.Note)
	input.Assignee = strings.ToLower(input.Assignee)
	input.IdempotencyKey = strings.ToLower(input.IdempotencyKey)
	postgres := h.platformPostgres()
	if !uuidPattern.MatchString(input.Assignee) || !uuidPattern.MatchString(input.IdempotencyKey) || input.Assignee == p.Subject ||
		input.Note == "" || utf8.RuneCountInString(input.Note) > 500 || (postgres && strings.ContainsRune(input.Note, 0)) {
		writeError(w, problem(422, "invalid_transfer", "转派需要其他办理人的UUID、幂等键及1至500字说明"))
		return
	}
	if r.Header.Get("If-Match") == "" {
		writeError(w, problem(428, "precondition_required", "转派需要当前待办的强ETag"))
		return
	}
	var out c.ApprovalTransferResult
	err = h.withReplyTarget(r.Context(), p, target, true, func(tx *sql.Tx, _ c.Decision, d c.Definition) error {
		ctx := r.Context()
		patch, err := h.authorize(ctx, p, "instance.patch", d.ID)
		if err != nil {
			return err
		}
		if _, err = selectManagedFields(ctx, tx, d, nil, p.TenantID, target.RecordID, patch.RowFilter, true, postgres); err != nil {
			return err
		}
		var state, assignee string
		var bindingRaw sql.NullString
		var revision int64
		const lookup = "SELECT assignee,state,lifecycle_binding,revision FROM af_data_record_approvals WHERE " + commentScope + " AND id=? FOR UPDATE"
		err = tx.QueryRowContext(ctx, managedSQL(lookup, postgres), p.TenantID, d.ID, target.RecordID, id).Scan(&assignee, &state, &bindingRaw, &revision)
		if err == sql.ErrNoRows {
			return problem(404, "not_found", "审批不可访问")
		}
		if err != nil {
			return err
		}
		hash := digest(input)
		var existingHash, actor, recipient, etag string
		const receipt = "SELECT request_hash,actor,to_assignee,result_etag FROM af_data_approval_transfers WHERE " + commentScope + " AND approval_id=? AND id=?"
		err = tx.QueryRowContext(ctx, managedSQL(receipt, postgres), p.TenantID, d.ID, target.RecordID, id, input.IdempotencyKey).Scan(&existingHash, &actor, &recipient, &etag)
		if err == nil {
			if actor != p.Subject {
				return problem(404, "not_found", "转派回执不可访问")
			}
			if existingHash != hash {
				return problem(409, "idempotency_conflict", "此幂等键已用于不同转派")
			}
			out = c.ApprovalTransferResult{ApprovalID: id, Assignee: recipient, ETag: etag}
			return h.recheck(ctx, p, "instance.patch", d.ID, patch)
		}
		if err != sql.ErrNoRows {
			return err
		}
		if assignee != p.Subject {
			return problem(404, "not_found", "审批不可访问")
		}
		if state != "pending" {
			return problem(409, "approval_resolved", "审批已经处理")
		}
		if r.Header.Get("If-Match") != strconv.Quote(approvalETag(p.TenantID, d.ID, target.RecordID, id, assignee, state, revision)) {
			return problem(412, "precondition_failed", "待办已改变，请重新读取")
		}
		var binding stageApprovalBinding
		if !bindingRaw.Valid || json.Unmarshal([]byte(bindingRaw.String), &binding) != nil || binding.Assignee != "" || binding.RoundID == "" {
			return problem(422, "transfer_unsupported", "当前仅支持角色或用户组阶段待办的池内转派")
		}
		if binding.Delegation != nil {
			return problem(409, "delegation_exists", "请先撤回委托再转派")
		}
		if d.Schema.Lifecycle == nil {
			return problem(409, "lifecycle_approval_changed", "审批流程已改变")
		}
		stage, _, _, err := readManagedLifecycleStage(ctx, tx, p.TenantID, d.ID, target.RecordID, postgres)
		if err != nil {
			return err
		}
		current := lifecycleApprovalFor(d.Schema.Lifecycle, stage)
		if stage != binding.StageID || current == nil || !current.SameRouting(binding.LifecycleApproval) {
			return problem(409, "lifecycle_approval_changed", "审批阶段已改变")
		}
		if err = h.checkApprovalMembers(ctx, tx, p.TenantID, d, target.RecordID, binding, []string{p.Subject, input.Assignee}); err != nil {
			return err
		}
		duplicate, err := h.approvalSeatTaken(ctx, tx, p.TenantID, d.ID, target.RecordID, id, binding.RoundID, input.Assignee)
		if err != nil {
			return err
		}
		if duplicate {
			return problem(409, "approval_duplicate_assignee", "此人已在本轮承担待办，不能合并审批席位")
		}
		const update = "UPDATE af_data_record_approvals SET assignee=?,revision=revision+1 WHERE " + commentScope + " AND id=?"
		if _, err = tx.ExecContext(ctx, managedSQL(update, postgres), input.Assignee, p.TenantID, d.ID, target.RecordID, id); err != nil {
			return err
		}
		out = c.ApprovalTransferResult{ApprovalID: id, Assignee: input.Assignee, ETag: approvalETag(p.TenantID, d.ID, target.RecordID, id, input.Assignee, state, revision+1)}
		insert := `INSERT INTO af_data_approval_transfers
			(tenant_id,schema_id,entity_id,approval_id,id,actor,from_assignee,to_assignee,note,request_hash,result_etag,created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,` + managedNow(postgres) + `)`
		if _, err = tx.ExecContext(ctx, managedSQL(insert, postgres), p.TenantID, d.ID, target.RecordID, id, input.IdempotencyKey, p.Subject, assignee, input.Assignee, input.Note, hash, out.ETag); err != nil {
			return err
		}
		if err = h.checkApprovalMembers(ctx, tx, p.TenantID, d, target.RecordID, binding, []string{p.Subject, input.Assignee}); err != nil {
			return err
		}
		return h.recheck(ctx, p, "instance.patch", d.ID, patch)
	})
	if err != nil {
		writeError(w, platformWriteError(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", strconv.Quote(out.ETag))
	writeJSON(w, 200, out)
}

func (h *handler) approvalTransferHistory(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	target := inboxReply{SchemaID: r.PathValue("schemaId"), RecordID: r.PathValue("entityId")}
	id := r.PathValue("approvalId")
	if !uuidPattern.MatchString(id) || !uuidPattern.MatchString(target.SchemaID) || !uuidPattern.MatchString(target.RecordID) {
		writeError(w, problem(404, "not_found", "审批不可访问"))
		return
	}
	out := []c.ApprovalTransferEvent{}
	more := false
	err = h.withReplyTarget(r.Context(), p, target, false, func(tx *sql.Tx, _ c.Decision, d c.Definition) error {
		ctx := r.Context()
		var allowed bool
		const access = `SELECT EXISTS(SELECT 1 FROM af_data_record_approvals a
			WHERE a.tenant_id=? AND a.schema_id=? AND a.entity_id=? AND a.id=?
			AND (a.assignee=? OR a.submitted_by=? OR ` + approvalHistoryParticipantSQL + `))`
		err := tx.QueryRowContext(ctx, h.managedSQL(access), p.TenantID, d.ID, target.RecordID, id, p.Subject, p.Subject, p.Subject, p.Subject, p.Subject, p.Subject).Scan(&allowed)
		if err != nil {
			return err
		}
		if !allowed {
			return problem(404, "not_found", "审批轨迹不可访问")
		}
		const history = "SELECT id,actor,from_assignee,to_assignee,note,created_at FROM af_data_approval_transfers WHERE " + commentScope + " AND approval_id=? ORDER BY created_at DESC,id DESC LIMIT 51"
		rows, err := tx.QueryContext(ctx, h.managedSQL(history), p.TenantID, d.ID, target.RecordID, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var event c.ApprovalTransferEvent
			var at time.Time
			if err = rows.Scan(&event.ID, &event.Actor, &event.FromAssignee, &event.ToAssignee, &event.Note, &at); err != nil {
				return err
			}
			if len(out) == 50 {
				more = true
				break
			}
			event.At = at.UTC().Format(time.RFC3339Nano)
			out = append(out, event)
		}
		return rows.Err()
	})
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"data": out, "hasMore": more})
}
