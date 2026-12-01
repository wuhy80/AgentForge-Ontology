package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type recordApproval struct {
	ID          string     `json:"id"`
	Assignee    string     `json:"assignee"`
	State       string     `json:"state"`
	Note        string     `json:"note,omitempty"`
	SubmittedBy string     `json:"submittedBy"`
	SubmittedAt time.Time  `json:"submittedAt"`
	DecidedAt   *time.Time `json:"decidedAt,omitempty"`
	CanDecide   bool       `json:"canDecide"`
}

func (h *handler) recordApprovals(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	target := inboxReply{SchemaID: r.PathValue("schemaId"), RecordID: r.PathValue("entityId")}
	id := r.PathValue("approvalId")
	if !uuidPattern.MatchString(target.SchemaID) || !uuidPattern.MatchString(target.RecordID) ||
		(r.Method == http.MethodPut && !uuidPattern.MatchString(id)) {
		writeError(w, problem(404, "not_found", "????????"))
		return
	}
	var input struct {
		Assignee string `json:"assignee,omitempty"`
		Decision string `json:"decision,omitempty"`
		Note     string `json:"note,omitempty"`
	}
	if r.Method != http.MethodGet {
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		if err := decode(w, r, &input); err != nil {
			writeError(w, err)
			return
		}
		input.Note = strings.TrimSpace(input.Note)
		if (r.Method == http.MethodPost && (!uuidPattern.MatchString(input.Assignee) || input.Assignee == p.Subject || input.Decision != "" || input.Note != "")) ||
			(r.Method == http.MethodPut && (input.Assignee != "" || (input.Decision != "approve" && input.Decision != "return") ||
				(input.Decision == "return" && input.Note == "") || utf8.RuneCountInString(input.Note) > 1000)) {
			writeError(w, problem(422, "invalid_approval", "???????????"))
			return
		}
	}
	page := []recordApproval{}
	err = h.withReplyTarget(ctx, p, target, r.Method != http.MethodGet, func(tx *sql.Tx, _ c.Decision, d c.Definition) error {
		args := []any{p.TenantID, target.SchemaID, target.RecordID}
		switch r.Method {
		case http.MethodGet:
			rows, err := tx.QueryContext(ctx, "SELECT id,assignee,state,note,submitted_by,submitted_at,decided_at FROM af_data_record_approvals WHERE "+commentScope+" AND (assignee=? OR submitted_by=?) ORDER BY submitted_at DESC,id DESC LIMIT 50", append(args, p.Subject, p.Subject)...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var row recordApproval
				if err := rows.Scan(&row.ID, &row.Assignee, &row.State, &row.Note, &row.SubmittedBy, &row.SubmittedAt, &row.DecidedAt); err != nil {
					return err
				}
				row.CanDecide = row.Assignee == p.Subject && row.State == "pending"
				page = append(page, row)
			}
			return rows.Err()
		case http.MethodPost:
			change, err := h.authorize(ctx, p, "instance.patch", target.SchemaID)
			if err != nil {
				return err
			}
			if _, err := selectInstanceFields(ctx, tx, d, nil, p.TenantID, target.RecordID, change.RowFilter, false); err != nil {
				return err
			}
			if err := h.validateMentionTargets(ctx, c.MentionTargetCheck{Actor: p, TargetIDs: []string{input.Assignee}}); err != nil {
				return err
			}
			recipient := c.Principal{TenantID: p.TenantID, Subject: input.Assignee, ExpiresAt: time.Now().Add(time.Minute).Unix()}
			read, err := h.authorize(ctx, recipient, "instance.read", target.SchemaID)
			if err != nil {
				return mentionAccessError(err)
			}
			if _, err := selectInstanceFields(ctx, tx, d, nil, p.TenantID, target.RecordID, read.RowFilter, false); err != nil {
				return mentionAccessError(err)
			}
			var pending string
			err = tx.QueryRowContext(ctx, "SELECT id FROM af_data_record_approvals WHERE "+commentScope+" AND state='pending' LIMIT 1 FOR UPDATE", args...).Scan(&pending)
			if err == nil {
				return problem(409, "approval_pending", "?????????")
			}
			if err != sql.ErrNoRows {
				return err
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO af_data_record_approvals (tenant_id,schema_id,entity_id,id,assignee,submitted_by,submitted_at,state,note) VALUES (?,?,?,?,?,?,UTC_TIMESTAMP(6),'pending','')", append(args, c.NewID(), input.Assignee, p.Subject)...)
			if err != nil {
				return err
			}
			if err := h.recheck(ctx, recipient, "instance.read", target.SchemaID, read); err != nil {
				return mentionAccessError(err)
			}
			return h.recheck(ctx, p, "instance.patch", target.SchemaID, change)
		default:
			var state string
			var binding sql.NullString
			err := tx.QueryRowContext(ctx, "SELECT state,lifecycle_binding FROM af_data_record_approvals WHERE "+commentScope+" AND id=? AND assignee=? FOR UPDATE", append(args, id, p.Subject)...).Scan(&state, &binding)
			if err == sql.ErrNoRows {
				return problem(404, "not_found", "??????")
			}
			if err != nil {
				return err
			}
			if state != "pending" {
				return problem(409, "approval_resolved", "?????")
			}
			state = "approved"
			if input.Decision == "return" {
				state = "returned"
			}
			_, err = tx.ExecContext(ctx, "UPDATE af_data_record_approvals SET state=?,note=?,decided_at=UTC_TIMESTAMP(6) WHERE "+commentScope+" AND id=? AND assignee=?",
				append([]any{state, input.Note}, append(args, id, p.Subject)...)...)
			if err != nil || !binding.Valid {
				return err
			}
			return h.applyStageApproval(ctx, tx, r, p, d, target.RecordID, binding.String, input.Decision, input.Note)
		}
	})
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"data": page})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type stageApprovalBinding struct {
	StageID string `json:"stageId"`
	c.LifecycleApproval
}

func stageApprovalPending(ctx context.Context, tx *sql.Tx, tenant, schema, record string, l *c.SchemaLifecycle, stage string) (bool, error) {
	if lifecycleApprovalFor(l, stage) == nil {
		return false, nil
	}
	var pending bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM af_data_record_approvals WHERE "+commentScope+
		" AND state='pending' AND lifecycle_binding IS NOT NULL)", tenant, schema, record).Scan(&pending)
	return pending, err
}

func (h *handler) createStageApproval(ctx context.Context, tx *sql.Tx, p c.Principal, d c.Definition, record, stage string, approval c.LifecycleApproval) error {
	if approval.Assignee == p.Subject {
		return problem(422, "invalid_lifecycle_approval", "提交人不能办理本次审批")
	}
	recipient := c.Principal{TenantID: p.TenantID, Subject: approval.Assignee, ExpiresAt: time.Now().Add(time.Minute).Unix()}
	for _, op := range []string{"instance.read", "instance.patch"} {
		decision, err := h.authorize(ctx, recipient, op, d.ID)
		if err != nil {
			return mentionAccessError(err)
		}
		if _, err := selectInstanceFields(ctx, tx, d, nil, p.TenantID, record, decision.RowFilter, false); err != nil {
			return mentionAccessError(err)
		}
		if err := h.recheck(ctx, recipient, op, d.ID, decision); err != nil {
			return mentionAccessError(err)
		}
	}
	var pending string
	err := tx.QueryRowContext(ctx, "SELECT id FROM af_data_record_approvals WHERE "+commentScope+" AND state='pending' LIMIT 1 FOR UPDATE", p.TenantID, d.ID, record).Scan(&pending)
	if err == nil {
		return problem(409, "approval_pending", "记录已有待处理审批")
	}
	if err != sql.ErrNoRows {
		return err
	}
	raw, err := json.Marshal(stageApprovalBinding{StageID: stage, LifecycleApproval: approval})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO af_data_record_approvals (tenant_id,schema_id,entity_id,id,assignee,submitted_by,submitted_at,state,note,lifecycle_binding) VALUES (?,?,?,?,?,?,UTC_TIMESTAMP(6),'pending','',?)",
		p.TenantID, d.ID, record, c.NewID(), approval.Assignee, p.Subject, string(raw))
	return err
}

func (h *handler) applyStageApproval(ctx context.Context, tx *sql.Tx, r *http.Request, p c.Principal, d c.Definition, record, raw, decision, note string) error {
	var binding stageApprovalBinding
	if err := json.Unmarshal([]byte(raw), &binding); err != nil {
		return err
	}
	if d.Schema.Lifecycle == nil || utf8.RuneCountInString(note) > c.MaxLifecycleNoteRunes {
		return problem(409, "invalid_lifecycle_approval", "记录流程不可用或审批意见超出流程长度限制")
	}
	stage, _, _, err := readLifecycleStage(ctx, tx, p.TenantID, d.ID, record)
	if err != nil {
		return err
	}
	approval := lifecycleApprovalFor(d.Schema.Lifecycle, stage)
	if stage != binding.StageID || approval == nil || *approval != binding.LifecycleApproval {
		return problem(409, "lifecycle_approval_changed", "审批阶段配置已改变")
	}
	moveID := approval.ApproveTransitionID
	if decision == "return" {
		moveID = approval.ReturnTransitionID
	}
	move, ok := lifecycleTransition(d.Schema.Lifecycle, moveID)
	if !ok || move.From != stage {
		return problem(409, "lifecycle_approval_changed", "审批流转配置已改变")
	}
	patch, err := h.authorize(ctx, p, "instance.patch", d.ID)
	if err != nil {
		return err
	}
	if _, err := selectInstanceFields(ctx, tx, d, nil, p.TenantID, record, patch.RowFilter, true); err != nil {
		return err
	}
	if err := h.applyLifecycleTransition(ctx, tx, r, p, d, record, move, note); err != nil {
		return err
	}
	return h.recheck(ctx, p, "instance.patch", d.ID, patch)
}
