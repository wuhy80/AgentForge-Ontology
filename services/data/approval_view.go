package data

import (
	"context"
	"database/sql"
	"encoding/json"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) stageApprovalView(ctx context.Context, tx *sql.Tx, p c.Principal, d c.Definition, record, stage string) ([]c.StageApprovalTask, error) {
	var id, assignee, submitted, state, raw string
	err := tx.QueryRowContext(ctx, "SELECT id,assignee,submitted_by,state,lifecycle_binding FROM af_data_record_approvals WHERE "+commentScope+" AND lifecycle_binding IS NOT NULL ORDER BY submitted_at DESC,id DESC LIMIT 1", p.TenantID, d.ID, record).Scan(&id, &assignee, &submitted, &state, &raw)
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
	task := c.StageApprovalTask{ID: id, Mode: binding.Mode}
	if task.Mode == "" {
		task.Mode = "any"
	}
	participant := submitted == p.Subject
	canDecide := state == "pending" && assignee == p.Subject
	if binding.RoundID == "" {
		participant = participant || assignee == p.Subject
		if state == "pending" {
			task.Pending = 1
		} else {
			return nil, nil
		}
	} else {
		rows, err := tx.QueryContext(ctx, "SELECT id,assignee,state FROM af_data_record_approvals WHERE "+commentScope+" AND JSON_UNQUOTE(JSON_EXTRACT(lifecycle_binding,'$.roundId'))=? ORDER BY id LIMIT 21", p.TenantID, d.ID, record, binding.RoundID)
		if err != nil {
			return nil, err
		}
		count := 0
		for rows.Next() {
			var rowID, who, status string
			if err = rows.Scan(&rowID, &who, &status); err != nil {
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
			if who == p.Subject {
				participant = true
				task.ID = rowID
				canDecide = status == "pending"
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
		return nil, nil
	}
	if canDecide {
		if err = h.checkApprovalMember(ctx, tx, p.TenantID, d, record, binding, p.Subject); err != nil {
			if !approvalAccessDenied(err) {
				return nil, err
			}
		} else {
			task.CanDecide = true
		}
	}
	return []c.StageApprovalTask{task}, nil
}
