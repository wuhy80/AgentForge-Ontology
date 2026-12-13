package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) stageApprovalView(ctx context.Context, tx *sql.Tx, p c.Principal, d c.Definition, record, stage string) ([]c.StageApprovalTask, error) {
	var id, assignee, submitted, state, raw string
	var revision int64
	err := tx.QueryRowContext(ctx, "SELECT id,assignee,submitted_by,state,lifecycle_binding,revision FROM af_data_record_approvals WHERE "+commentScope+" AND lifecycle_binding IS NOT NULL ORDER BY submitted_at DESC,id DESC LIMIT 1", p.TenantID, d.ID, record).Scan(&id, &assignee, &submitted, &state, &raw, &revision)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var binding stageApprovalBinding
	if err = json.Unmarshal([]byte(raw), &binding); err != nil {
		return nil, err
	}
	if binding.StageID != stage {
		return nil, nil
	}
	task := c.StageApprovalTask{ID: id, Mode: binding.Mode, ETag: approvalETag(p.TenantID, d.ID, record, id, assignee, state, revision)}
	if task.Mode == "" {
		task.Mode = "any"
	}
	participant := submitted == p.Subject
	canDecide := state == "pending" && assignee == p.Subject
	owner := assignee
	selectedState := state
	active := binding.delegateActive(time.Now())
	if active {
		canDecide = state == "pending" && binding.Delegation.Subject == p.Subject
	}
	if binding.RoundID == "" {
		participant = participant || assignee == p.Subject || (binding.Delegation != nil && binding.Delegation.Subject == p.Subject)
		if state == "pending" {
			task.Pending = 1
		} else {
			return nil, nil
		}
	} else {
		rows, err := tx.QueryContext(ctx, "SELECT id,assignee,state,revision,lifecycle_binding FROM af_data_record_approvals WHERE "+commentScope+" AND JSON_UNQUOTE(JSON_EXTRACT(lifecycle_binding,'$.roundId'))=? ORDER BY id LIMIT 21", p.TenantID, d.ID, record, binding.RoundID)
		if err != nil {
			return nil, err
		}
		count := 0
		for rows.Next() {
			var rowID, who, status, rowRaw string
			var rowRevision int64
			if err = rows.Scan(&rowID, &who, &status, &rowRevision, &rowRaw); err != nil {
				rows.Close()
				return nil, err
			}
			count++
			if status == "pending" {
				task.Pending++
			}
			if status == "approved" {
				task.Approved++
			}
			var rowBinding stageApprovalBinding
			if err = json.Unmarshal([]byte(rowRaw), &rowBinding); err != nil {
				rows.Close()
				return nil, err
			}
			if who == p.Subject || (rowBinding.Delegation != nil && rowBinding.Delegation.Subject == p.Subject) {
				participant = true
				task.ID = rowID
				task.ETag = approvalETag(p.TenantID, d.ID, record, rowID, who, status, rowRevision)
				owner, binding = who, rowBinding
				selectedState = status
				active = binding.delegateActive(time.Now())
				canDecide = status == "pending" && ((who == p.Subject && !active) || (active && binding.Delegation.Subject == p.Subject))
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if count > c.MaxApprovalCandidates {
			return nil, problem(409, "approval_corrupt", "审批人数超限")
		}
		if task.Pending == 0 {
			return nil, nil
		}
	}
	if !participant {
		var priorID, priorAssignee, priorState, priorRaw string
		var priorRevision int64
		err := tx.QueryRowContext(ctx, "SELECT a.id,a.assignee,a.state,a.revision,a.lifecycle_binding FROM af_data_record_approvals a WHERE a.tenant_id=? AND a.schema_id=? AND a.entity_id=? AND JSON_UNQUOTE(JSON_EXTRACT(a.lifecycle_binding,'$.roundId'))=? AND (EXISTS(SELECT 1 FROM af_data_approval_transfers e WHERE e.tenant_id=a.tenant_id AND e.schema_id=a.schema_id AND e.entity_id=a.entity_id AND e.approval_id=a.id AND (e.actor=? OR e.from_assignee=? OR e.to_assignee=?)) OR EXISTS(SELECT 1 FROM af_data_approval_delegations e WHERE e.tenant_id=a.tenant_id AND e.schema_id=a.schema_id AND e.entity_id=a.entity_id AND e.approval_id=a.id AND e.delegate_id=?)) ORDER BY a.id LIMIT 1", p.TenantID, d.ID, record, binding.RoundID, p.Subject, p.Subject, p.Subject, p.Subject).Scan(&priorID, &priorAssignee, &priorState, &priorRevision, &priorRaw)
		if err == sql.ErrNoRows {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		task.ID = priorID
		owner, selectedState = priorAssignee, priorState
		if err = json.Unmarshal([]byte(priorRaw), &binding); err != nil {
			return nil, err
		}
		task.ETag = approvalETag(p.TenantID, d.ID, record, priorID, priorAssignee, priorState, priorRevision)
	}
	if canDecide {
		if err = h.checkApprovalVote(ctx, tx, p.TenantID, d, record, binding, owner, p.Subject); err != nil {
			if !approvalAccessDenied(err) {
				return nil, err
			}
		} else {
			task.CanDecide = true
			task.CanTransfer = owner == p.Subject && binding.Delegation == nil && binding.Assignee == "" && binding.RoundID != ""
			task.CanDelegate = owner == p.Subject && binding.Delegation == nil
		}
	}
	if selectedState == "pending" && owner == p.Subject && binding.Delegation != nil {
		if err = h.checkApprovalRecordAccess(ctx, tx, p.TenantID, p.Subject, d, record); err == nil {
			task.CanRevokeDelegation = true
		} else if !approvalAccessDenied(err) {
			return nil, err
		}
	}
	if binding.Delegation != nil {
		task.DelegateID, task.DelegateUntil = binding.Delegation.Subject, &binding.Delegation.Until
	}
	task.RequiresDecisionETag = binding.DelegationGuard
	return []c.StageApprovalTask{task}, nil
}
