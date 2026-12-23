package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) resolveApprovalCandidates(ctx context.Context, tenant, submitter string, approval c.LifecycleApproval) (c.ApprovalCandidates, error) {
	if approval.Assignee != "" {
		return c.ApprovalCandidates{UserIDs: []string{approval.Assignee}}, nil
	}
	input := c.ApprovalCandidateRequest{TenantID: tenant, RoleID: approval.AssigneeRoleID, UserGroupID: approval.AssigneeUserGroupID, ExcludeUserID: submitter}
	data, _ := json.Marshal(input)
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(h.cfg.MetadataURL, "/")+"/internal/identity/approval-candidates", bytes.NewReader(data))
	if err != nil {
		return c.ApprovalCandidates{}, err
	}
	req.Header.Set("Authorization", "Bearer "+h.cfg.ServiceToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return c.ApprovalCandidates{}, problem(503, "identity_unavailable", "无法核对审批候选人")
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 || resp.StatusCode == 422 {
		return c.ApprovalCandidates{}, problem(422, "approval_selector_unavailable", "审批选择器不可用或候选人数超限")
	}
	var out c.ApprovalCandidates
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out) != nil || out.State == "" || len(out.UserIDs) > c.MaxApprovalCandidates {
		return out, problem(503, "identity_unavailable", "无法核对审批候选人")
	}
	seen := map[string]bool{}
	for _, id := range out.UserIDs {
		if !uuidPattern.MatchString(id) || seen[id] || id == submitter {
			return out, problem(503, "identity_unavailable", "审批候选人回执不合法")
		}
		seen[id] = true
	}
	return out, nil
}

func approvalAccessDenied(err error) bool {
	var failure *apiError
	return errors.As(err, &failure) && (failure.status == 401 || failure.status == 403 || failure.status == 404 || failure.code == "approval_selector_unavailable")
}

func (h *handler) checkApprovalRecordAccess(ctx context.Context, tx *sql.Tx, tenant, subject string, d c.Definition, record string) error {
	p := c.Principal{TenantID: tenant, Subject: subject, ExpiresAt: time.Now().Add(time.Minute).Unix()}
	for _, op := range []string{"instance.read", "instance.patch"} {
		decision, err := h.authorize(ctx, p, op, d.ID)
		if err != nil {
			return err
		}
		if _, err = selectManagedFields(ctx, tx, d, nil, tenant, record, decision.RowFilter, false, h.platformPostgres()); err != nil {
			return err
		}
		if err = h.recheck(ctx, p, op, d.ID, decision); err != nil {
			return err
		}
	}
	return nil
}

// Bind the round ID once, with the rest of the statement in managedSQL.
func approvalRoundSQL(postgres bool) string {
	if postgres {
		return "(lifecycle_binding->>'roundId')=?"
	}
	return "JSON_UNQUOTE(JSON_EXTRACT(lifecycle_binding,'$.roundId'))=?"
}

// Transfers and delegations must not merge seats, including votes already cast.
// The caller holds the record lock for the whole check and reassignment.
func (h *handler) approvalSeatTaken(ctx context.Context, tx *sql.Tx, tenant, schema, record, id, round, subject string) (bool, error) {
	postgres := h.platformPostgres()
	actors := "assignee=? OR JSON_UNQUOTE(JSON_EXTRACT(lifecycle_binding,'$.delegation.subject'))=? OR JSON_UNQUOTE(JSON_EXTRACT(lifecycle_binding,'$.decidedBy'))=?"
	if postgres {
		actors = "assignee=? OR (lifecycle_binding #>> '{delegation,subject}')=? OR (lifecycle_binding->>'decidedBy')=?"
	}
	query := "SELECT EXISTS(SELECT 1 FROM af_data_record_approvals WHERE " + commentScope +
		" AND id<>? AND " + approvalRoundSQL(postgres) + " AND (" + actors + "))"
	var taken bool
	err := tx.QueryRowContext(ctx, managedSQL(query, postgres), tenant, schema, record, id, round, subject, subject, subject).Scan(&taken)
	return taken, err
}

func (h *handler) approvalAssignees(ctx context.Context, tx *sql.Tx, p c.Principal, d c.Definition, record string, approval c.LifecycleApproval) ([]string, error) {
	candidates, err := h.resolveApprovalCandidates(ctx, p.TenantID, p.Subject, approval)
	if err != nil {
		return nil, err
	}
	eligible := []string{}
	for _, id := range candidates.UserIDs {
		if id == p.Subject {
			continue
		}
		if err := h.checkApprovalRecordAccess(ctx, tx, p.TenantID, id, d, record); err != nil {
			if approval.Assignee == "" && approvalAccessDenied(err) {
				continue
			}
			return nil, mentionAccessError(err)
		}
		eligible = append(eligible, id)
	}
	if len(eligible) == 0 {
		return nil, problem(422, "approval_no_candidates", "没有具有当前记录读写权限的审批候选人")
	}
	if approval.Assignee == "" {
		latest, err := h.resolveApprovalCandidates(ctx, p.TenantID, p.Subject, approval)
		if err != nil {
			return nil, err
		}
		if digest(latest) != digest(candidates) {
			return nil, problem(409, "approval_selector_changed", "审批候选人已改变，请重试")
		}
	}
	return eligible, nil
}

func (h *handler) checkApprovalMember(ctx context.Context, tx *sql.Tx, tenant string, d c.Definition, record string, binding stageApprovalBinding, subject string) error {
	return h.checkApprovalMembers(ctx, tx, tenant, d, record, binding, []string{subject})
}

func (h *handler) checkApprovalMembers(ctx context.Context, tx *sql.Tx, tenant string, d c.Definition, record string, binding stageApprovalBinding, subjects []string) error {
	candidates, err := h.resolveApprovalCandidates(ctx, tenant, binding.SubmittedBy, binding.LifecycleApproval)
	if err != nil {
		return err
	}
	for _, subject := range subjects {
		if !slices.Contains(candidates.UserIDs, subject) {
			return problem(403, "approval_membership_changed", "审批人的角色或用户组资格已改变")
		}
		if err = h.checkApprovalRecordAccess(ctx, tx, tenant, subject, d, record); err != nil {
			return err
		}
	}
	if binding.Assignee == "" {
		latest, err := h.resolveApprovalCandidates(ctx, tenant, binding.SubmittedBy, binding.LifecycleApproval)
		if err != nil {
			return err
		}
		if digest(latest) != digest(candidates) {
			return problem(409, "approval_selector_changed", "审批候选人已改变，请重试")
		}
	}
	return nil
}
