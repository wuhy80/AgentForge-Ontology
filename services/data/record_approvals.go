package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type recordApproval struct {
	AutoReminder         *c.ApprovalAutoReminder `json:"autoReminder,omitempty"`
	ID                   string                  `json:"id"`
	ETag                 string                  `json:"etag"`
	CanTransfer          bool                    `json:"canTransfer,omitempty"`
	CanRemind            bool                    `json:"canRemind,omitempty"`
	RemindAfter          *time.Time              `json:"remindAfter,omitempty"`
	DelegateID           string                  `json:"delegateId,omitempty"`
	DelegateUntil        *time.Time              `json:"delegateUntil,omitempty"`
	DecidedBy            string                  `json:"decidedBy,omitempty"`
	CanDelegate          bool                    `json:"canDelegate,omitempty"`
	CanRevokeDelegation  bool                    `json:"canRevokeDelegation,omitempty"`
	RequiresDecisionETag bool                    `json:"requiresDecisionETag,omitempty"`
	Assignee             string                  `json:"assignee"`
	State                string                  `json:"state"`
	Note                 string                  `json:"note,omitempty"`
	SubmittedBy          string                  `json:"submittedBy"`
	SubmittedAt          time.Time               `json:"submittedAt"`
	DecidedAt            *time.Time              `json:"decidedAt,omitempty"`
	CanDecide            bool                    `json:"canDecide"`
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
		writeError(w, problem(404, "not_found", "记录或审批不可访问"))
		return
	}
	postgres := h.platformPostgres()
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
				(input.Decision == "return" && input.Note == "") || utf8.RuneCountInString(input.Note) > 1000 ||
				(postgres && strings.IndexByte(input.Note, 0) >= 0))) {
			writeError(w, problem(422, "invalid_approval", "审批请求不合法"))
			return
		}
	}
	page := []recordApproval{}
	err = h.withReplyTarget(ctx, p, target, r.Method != http.MethodGet, func(tx *sql.Tx, _ c.Decision, d c.Definition) error {
		args := []any{p.TenantID, target.SchemaID, target.RecordID}
		switch r.Method {
		case http.MethodGet:
			bindings := map[string]stageApprovalBinding{}
			autoJob := `JSON_OBJECT('status',j.state,'sent',j.sent,'limit',j.max_sends,'nextAt',DATE_FORMAT(j.next_at,'%Y-%m-%dT%H:%i:%s.%fZ'),'failureCode',j.last_failure)`
			if postgres {
				autoJob = `json_build_object('status',j.state,'sent',j.sent,'limit',j.max_sends,'nextAt',to_char(j.next_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),'failureCode',j.last_failure)`
			}
			reminders := `(SELECT MAX(r.created_at) FROM af_data_approval_reminders r
				WHERE r.tenant_id=a.tenant_id AND r.schema_id=a.schema_id AND r.entity_id=a.entity_id AND r.approval_id=a.id),
				(SELECT ` + autoJob + ` FROM af_data_approval_reminder_jobs j
				WHERE j.tenant_id=a.tenant_id AND j.schema_id=a.schema_id AND j.entity_id=a.entity_id AND j.approval_id=a.id)`
			query := `SELECT id,assignee,state,note,submitted_by,submitted_at,decided_at,lifecycle_binding,revision,` + reminders + "," + h.platformNow() +
				" FROM af_data_record_approvals a WHERE " + commentScope + ` AND (assignee=? OR submitted_by=?
				OR ` + approvalHistoryParticipantSQL + `)
				ORDER BY submitted_at DESC,id DESC LIMIT 50`
			rows, err := tx.QueryContext(ctx, h.platformBind(query), append(args, p.Subject, p.Subject, p.Subject, p.Subject, p.Subject, p.Subject)...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var row recordApproval
				var raw sql.NullString
				var revision int64
				var now time.Time
				var reminded sql.NullTime
				var auto sql.NullString
				if err := rows.Scan(&row.ID, &row.Assignee, &row.State, &row.Note, &row.SubmittedBy, &row.SubmittedAt, &row.DecidedAt, &raw, &revision, &reminded, &auto, &now); err != nil {
					return err
				}
				if postgres && raw.Valid && d.Schema.Lifecycle == nil {
					return problem(422, "unsupported_lifecycle", "当前模型未声明审批流程")
				}
				if auto.Valid {
					row.AutoReminder = &c.ApprovalAutoReminder{}
					if err := json.Unmarshal([]byte(auto.String), row.AutoReminder); err != nil {
						return err
					}
					row.AutoReminder.CanStop = row.AutoReminder.Status == "active" && row.SubmittedBy == p.Subject
					if row.AutoReminder.Status != "active" {
						row.AutoReminder.NextAt = ""
					}
				}
				row.CanDecide = row.Assignee == p.Subject && row.State == "pending"
				row.ETag = approvalETag(p.TenantID, d.ID, target.RecordID, row.ID, row.Assignee, row.State, revision)
				if reminded.Valid {
					next := reminded.Time.Add(approvalReminderInterval)
					row.RemindAfter = &next
				}
				row.CanRemind = raw.Valid && row.State == "pending" && row.SubmittedBy == p.Subject && (row.RemindAfter == nil || !now.Before(*row.RemindAfter))
				if raw.Valid {
					var binding stageApprovalBinding
					if err := json.Unmarshal([]byte(raw.String), &binding); err != nil {
						return err
					}
					bindings[row.ID] = binding
					row.RequiresDecisionETag, row.DecidedBy = binding.DelegationGuard, binding.DecidedBy
					if binding.Delegation != nil {
						row.DelegateID, row.DelegateUntil = binding.Delegation.Subject, &binding.Delegation.Until
					}
					active := binding.delegateActive(now)
					row.CanDecide = row.State == "pending" && ((row.Assignee == p.Subject && !active) || (active && row.DelegateID == p.Subject))
					row.CanTransfer = row.CanDecide && row.Assignee == p.Subject && binding.Assignee == "" && binding.Delegation == nil
					row.CanDelegate = row.State == "pending" && row.Assignee == p.Subject && binding.Delegation == nil
					row.CanRevokeDelegation = row.State == "pending" && row.Assignee == p.Subject && binding.Delegation != nil
				}
				page = append(page, row)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			rows.Close()
			remindAccessChecked, remindAllowed := false, false
			for i := range page {
				if page[i].CanRemind || (page[i].AutoReminder != nil && page[i].AutoReminder.CanStop) {
					if !remindAccessChecked {
						accessErr := h.checkApprovalRecordAccess(ctx, tx, p.TenantID, p.Subject, d, target.RecordID)
						if accessErr != nil && !approvalAccessDenied(accessErr) {
							return accessErr
						}
						remindAccessChecked, remindAllowed = true, accessErr == nil
					}
					page[i].CanRemind = page[i].CanRemind && remindAllowed
					if page[i].AutoReminder != nil {
						page[i].AutoReminder.CanStop = page[i].AutoReminder.CanStop && remindAllowed
					}
				}
				if binding, ok := bindings[page[i].ID]; ok {
					if page[i].CanRevokeDelegation {
						accessErr := h.checkApprovalRecordAccess(ctx, tx, p.TenantID, p.Subject, d, target.RecordID)
						if accessErr != nil && !approvalAccessDenied(accessErr) {
							return accessErr
						}
						page[i].CanRevokeDelegation = accessErr == nil
					}
					if !page[i].CanDecide && !page[i].CanDelegate {
						continue
					}
					if err := h.checkApprovalVote(ctx, tx, p.TenantID, d, target.RecordID, binding, page[i].Assignee, p.Subject); err != nil {
						if !approvalAccessDenied(err) {
							return err
						}
						page[i].CanDecide = false
						page[i].CanTransfer = false
						page[i].CanDelegate = false
					}
				}
			}
			return nil
		case http.MethodPost:
			change, err := h.authorize(ctx, p, "instance.patch", target.SchemaID)
			if err != nil {
				return err
			}
			if _, err := selectManagedFields(ctx, tx, d, nil, p.TenantID, target.RecordID, change.RowFilter, false, postgres); err != nil {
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
			if _, err := selectManagedFields(ctx, tx, d, nil, p.TenantID, target.RecordID, read.RowFilter, false, postgres); err != nil {
				return mentionAccessError(err)
			}
			var pending string
			// All pending tasks block submission, including any stage task.
			err = tx.QueryRowContext(ctx, h.platformBind("SELECT id FROM af_data_record_approvals WHERE "+commentScope+" AND state='pending' LIMIT 1 FOR UPDATE"), args...).Scan(&pending)
			if err == nil {
				return problem(409, "approval_pending", "记录已有待处理审批")
			}
			if err != sql.ErrNoRows {
				return err
			}
			insert := "INSERT INTO af_data_record_approvals (tenant_id,schema_id,entity_id,id,assignee,submitted_by,submitted_at,state,note) VALUES (?,?,?,?,?,?," + h.platformNow() + ",'pending','')"
			_, err = tx.ExecContext(ctx, h.platformBind(insert), append(args, c.NewID(), input.Assignee, p.Subject)...)
			if err != nil {
				return err
			}
			if err := h.recheck(ctx, recipient, "instance.read", target.SchemaID, read); err != nil {
				return mentionAccessError(err)
			}
			return h.recheck(ctx, p, "instance.patch", target.SchemaID, change)
		default:
			var state, owner string
			var binding sql.NullString
			var revision int64
			var now time.Time
			lookup := "SELECT state,lifecycle_binding,assignee,revision," + h.platformNow() + " FROM af_data_record_approvals WHERE " + commentScope + " AND id=? FOR UPDATE"
			err := tx.QueryRowContext(ctx, h.platformBind(lookup), append(args, id)...).Scan(&state, &binding, &owner, &revision, &now)
			if err == sql.ErrNoRows {
				return problem(404, "not_found", "审批不可访问")
			}
			if err != nil {
				return err
			}
			if postgres && binding.Valid && d.Schema.Lifecycle == nil {
				if p.Subject != owner {
					return problem(404, "not_found", "审批不可访问")
				}
				return problem(422, "unsupported_lifecycle", "当前模型未声明审批流程")
			}
			var parsed stageApprovalBinding
			if binding.Valid {
				if err = json.Unmarshal([]byte(binding.String), &parsed); err != nil {
					return err
				}
			}
			active := parsed.delegateActive(now)
			if p.Subject != owner && (!active || parsed.Delegation.Subject != p.Subject) {
				return problem(404, "not_found", "审批不可访问")
			}
			if active && p.Subject == owner {
				return problem(409, "delegation_active", "请先撤回委托再自行办理")
			}
			match := r.Header.Get("If-Match")
			if parsed.DelegationGuard && match == "" {
				return problem(428, "precondition_required", "委托过的待办决定需要强ETag")
			}
			if match != "" && match != strconv.Quote(approvalETag(p.TenantID, d.ID, target.RecordID, id, owner, state, revision)) {
				return problem(412, "precondition_failed", "待办已改变，请重新读取")
			}
			if state != "pending" {
				return problem(409, "approval_resolved", "审批已经处理")
			}
			state = "approved"
			if input.Decision == "return" {
				state = "returned"
			}
			if binding.Valid {
				parsed.DecidedBy = p.Subject
				encoded, encodeErr := json.Marshal(parsed)
				if encodeErr != nil {
					return encodeErr
				}
				binding.String = string(encoded)
			}
			update := "UPDATE af_data_record_approvals SET state=?,note=?,lifecycle_binding=?,decided_at=" + h.platformNow() + ",revision=revision+1 WHERE " + commentScope + " AND id=?"
			_, err = tx.ExecContext(ctx, h.platformBind(update),
				append([]any{state, input.Note, binding}, append(args, id)...)...)
			if err != nil || !binding.Valid {
				return err
			}
			if err = h.applyStageApproval(ctx, tx, r, p, d, target.RecordID, owner, binding.String, input.Decision, input.Note); err != nil {
				return err
			}
			// A completed round may have cancelled tasks owned by other approvers.
			finish := `UPDATE af_data_approval_reminder_jobs AS j SET state='completed',revision=revision+1
				WHERE j.tenant_id=? AND j.schema_id=? AND j.entity_id=? AND j.state='active'
				AND EXISTS (SELECT 1 FROM af_data_record_approvals a WHERE a.tenant_id=j.tenant_id AND a.schema_id=j.schema_id
					AND a.entity_id=j.entity_id AND a.id=j.approval_id AND a.state<>'pending')`
			_, err = tx.ExecContext(ctx, h.platformBind(finish), p.TenantID, d.ID, target.RecordID)
			return err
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
	Delegation      *approvalDelegation `json:"delegation,omitempty"`
	DelegationGuard bool                `json:"delegationGuard,omitempty"`
	DecidedBy       string              `json:"decidedBy,omitempty"`
	StageID         string              `json:"stageId"`
	RoundID         string              `json:"roundId,omitempty"`
	SubmittedBy     string              `json:"submittedBy,omitempty"`
	c.LifecycleApproval
}

func validateApprovalStage(l *c.SchemaLifecycle, stage c.LifecycleStage) error {
	a := stage.Approval
	if !a.ValidReminderPlan() {
		return problem(422, "invalid_approval_reminder", "自动催办配置不合法")
	}
	selectors := 0
	for _, id := range []string{a.Assignee, a.AssigneeRoleID, a.AssigneeUserGroupID} {
		if id != "" {
			if !uuidPattern.MatchString(id) {
				return problem(422, "invalid_lifecycle_approval", "审批选择器不合法")
			}
			selectors++
		}
	}
	if selectors != 1 || stage.ID == l.InitialStageID || stage.Routing != nil ||
		a.ApproveTransitionID == a.ReturnTransitionID || (a.Mode != "" && a.Mode != "any" && a.Mode != "all") {
		return problem(422, "invalid_lifecycle_approval", "审批阶段配置不合法")
	}
	for _, id := range []string{a.ApproveTransitionID, a.ReturnTransitionID} {
		move, ok := lifecycleTransition(l, id)
		if !ok || move.From != stage.ID || !stageKnown(l, move.To) {
			return problem(422, "invalid_lifecycle_approval", "审批阶段的通过或退回流转不合法")
		}
	}
	return nil
}

func (h *handler) stageApprovalPending(ctx context.Context, tx *sql.Tx, tenant, schema, record string, l *c.SchemaLifecycle, stage string) (bool, error) {
	if lifecycleApprovalFor(l, stage) == nil {
		return false, nil
	}
	var pending bool
	err := tx.QueryRowContext(ctx, h.platformBind("SELECT EXISTS(SELECT 1 FROM af_data_record_approvals WHERE "+commentScope+
		" AND state='pending' AND lifecycle_binding IS NOT NULL)"), tenant, schema, record).Scan(&pending)
	return pending, err
}

func (h *handler) createStageApproval(ctx context.Context, tx *sql.Tx, p c.Principal, d c.Definition, record, stage string, approval c.LifecycleApproval) error {
	if !approval.ValidReminderPlan() {
		return problem(422, "invalid_approval_reminder", "自动催办配置不合法")
	}
	if approval.Assignee == p.Subject {
		return problem(422, "invalid_lifecycle_approval", "提交人不能办理本次审批")
	}
	assignees, err := h.approvalAssignees(ctx, tx, p, d, record, approval)
	if err != nil {
		return err
	}
	var pending string
	err = tx.QueryRowContext(ctx, h.platformBind("SELECT id FROM af_data_record_approvals WHERE "+commentScope+" AND state='pending' LIMIT 1 FOR UPDATE"), p.TenantID, d.ID, record).Scan(&pending)
	if err == nil {
		return problem(409, "approval_pending", "记录已有待处理审批")
	}
	if err != sql.ErrNoRows {
		return err
	}
	raw, err := json.Marshal(stageApprovalBinding{StageID: stage, RoundID: c.NewID(), SubmittedBy: p.Subject, LifecycleApproval: approval})
	if err != nil {
		return err
	}
	insert := "INSERT INTO af_data_record_approvals (tenant_id,schema_id,entity_id,id,assignee,submitted_by,submitted_at,state,note,lifecycle_binding) VALUES (?,?,?,?,?,?," + h.platformNow() + ",'pending','',?)"
	ends := "TIMESTAMPADD(DAY,180,UTC_TIMESTAMP(6))"
	if h.platformPostgres() {
		ends = "statement_timestamp()+INTERVAL '180 days'"
	}
	job := "INSERT INTO af_data_approval_reminder_jobs (tenant_id,schema_id,entity_id,approval_id,request_key,state,next_at,ends_at,interval_minutes,max_sends) VALUES (?,?,?,?,?,'active'," + h.approvalReminderNextSQL() + "," + ends + ",?,?)"
	for _, assignee := range assignees {
		id := c.NewID()
		if _, err = tx.ExecContext(ctx, h.platformBind(insert), p.TenantID, d.ID, record, id, assignee, p.Subject, string(raw)); err != nil {
			return err
		}
		if approval.ReminderLimit > 0 {
			if _, err = tx.ExecContext(ctx, h.platformBind(job), p.TenantID, d.ID, record, id, c.NewID(), approval.ReminderAfterMinutes, approval.ReminderEveryMinutes, approval.ReminderLimit); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *handler) applyStageApproval(ctx context.Context, tx *sql.Tx, r *http.Request, p c.Principal, d c.Definition, record, owner, raw, decision, note string) error {
	var binding stageApprovalBinding
	if err := json.Unmarshal([]byte(raw), &binding); err != nil {
		return err
	}
	if d.Schema.Lifecycle == nil || utf8.RuneCountInString(note) > c.MaxLifecycleNoteRunes {
		return problem(409, "invalid_lifecycle_approval", "记录流程不可用或审批意见超出流程长度限制")
	}
	stage, _, _, err := readManagedLifecycleStage(ctx, tx, p.TenantID, d.ID, record, h.platformPostgres())
	if err != nil {
		return err
	}
	approval := lifecycleApprovalFor(d.Schema.Lifecycle, stage)
	if stage != binding.StageID || approval == nil || !approval.SameRouting(binding.LifecycleApproval) {
		return problem(409, "lifecycle_approval_changed", "审批阶段配置已改变")
	}
	if err := h.checkApprovalVote(ctx, tx, p.TenantID, d, record, binding, owner, p.Subject); err != nil {
		return err
	}
	if binding.RoundID != "" {
		var pending int
		round := commentScope + " AND " + approvalRoundSQL(h.platformPostgres())
		query := "SELECT assignee,state,lifecycle_binding FROM af_data_record_approvals WHERE " + round + " ORDER BY id LIMIT 21"
		rows, err := tx.QueryContext(ctx, h.platformBind(query), p.TenantID, d.ID, record, binding.RoundID)
		if err != nil {
			return err
		}
		approved := []string{}
		delegates := []string{}
		count := 0
		for rows.Next() {
			var who, state, raw string
			if err := rows.Scan(&who, &state, &raw); err != nil {
				rows.Close()
				return err
			}
			count++
			if state == "pending" {
				pending++
			}
			if state == "approved" {
				approved = append(approved, who)
				var vote stageApprovalBinding
				if err := json.Unmarshal([]byte(raw), &vote); err != nil {
					rows.Close()
					return err
				}
				if vote.DecidedBy != "" && vote.DecidedBy != who {
					delegates = append(delegates, vote.DecidedBy)
				}
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if count > c.MaxApprovalCandidates {
			return problem(409, "approval_corrupt", "审批人数超限")
		}
		if decision == "approve" && approval.Mode == "all" {
			if pending > 0 {
				if p.Subject != owner {
					return checkDelegationTime(ctx, tx, binding, h.platformPostgres())
				}
				return nil
			}
			if err := h.checkApprovalMembers(ctx, tx, p.TenantID, d, record, binding, approved); err != nil {
				return err
			}
			for _, actor := range delegates {
				// A vote accepted within its delegation period remains a vote after
				// expiry; delivery still requires the actual voter's current access.
				if err := h.checkApprovalRecordAccess(ctx, tx, p.TenantID, actor, d, record); err != nil {
					return err
				}
			}
		}
		cancel := "UPDATE af_data_record_approvals SET state='cancelled',decided_at=" + h.platformNow() + ",revision=revision+1 WHERE " + round + " AND state='pending'"
		if _, err = tx.ExecContext(ctx, h.platformBind(cancel), p.TenantID, d.ID, record, binding.RoundID); err != nil {
			return err
		}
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
	if _, err := selectManagedFields(ctx, tx, d, nil, p.TenantID, record, patch.RowFilter, true, h.platformPostgres()); err != nil {
		return err
	}
	if err := h.applyLifecycleTransition(ctx, tx, r, p, d, record, move, note); err != nil {
		return err
	}
	if err := h.recheck(ctx, p, "instance.patch", d.ID, patch); err != nil {
		return err
	}
	if p.Subject != owner {
		return checkDelegationTime(ctx, tx, binding, h.platformPostgres())
	}
	return nil
}
