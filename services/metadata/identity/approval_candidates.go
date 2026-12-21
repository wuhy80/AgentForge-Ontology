package identity

import (
	"context"
	"database/sql"
	"regexp"
	"slices"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

var approvalSelectorID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ResolveApprovalCandidates is an internal, metadata-only lookup. The Data
// service remains responsible for each candidate's current record permissions.
func (s *Store) ResolveApprovalCandidates(ctx context.Context, input c.ApprovalCandidateRequest) (c.ApprovalCandidates, error) {
	out := c.ApprovalCandidates{UserIDs: []string{}}
	if input.TenantID == "" || len(input.TenantID) > 128 || len(input.ExcludeUserID) > 255 || (input.RoleID == "") == (input.UserGroupID == "") || input.RoleID != "" && !approvalSelectorID.MatchString(input.RoleID) || input.UserGroupID != "" && !approvalSelectorID.MatchString(input.UserGroupID) {
		return out, problem(422, "invalid_approval_selector", "审批选择器不合法")
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, s.bind("SELECT authorization_state FROM af_identity_tenants WHERE tenant_id=? FOR SHARE"), input.TenantID).Scan(&out.State); err != nil {
			if err == sql.ErrNoRows {
				return problem(404, "approval_selector_unavailable", "审批选择器不可用")
			}
			return err
		}
		var found string
		query := "SELECT id FROM af_identity_user_groups WHERE tenant_id=? AND id=? AND enabled=TRUE"
		id := input.UserGroupID
		if input.RoleID != "" {
			query = "SELECT id FROM af_identity_roles WHERE tenant_id=? AND id=?"
			id = input.RoleID
		}
		if err := tx.QueryRowContext(ctx, s.bind(query), input.TenantID, id).Scan(&found); err != nil {
			if err == sql.ErrNoRows {
				return problem(404, "approval_selector_unavailable", "审批选择器不可用")
			}
			return err
		}
		filter := "EXISTS (SELECT 1 FROM af_identity_user_group_members m JOIN af_identity_user_groups g ON g.tenant_id=m.tenant_id AND g.id=m.group_id AND g.enabled=TRUE WHERE m.tenant_id=u.tenant_id AND m.user_id=u.id AND m.group_id=?)"
		args := []any{input.TenantID, input.ExcludeUserID, input.UserGroupID}
		if input.RoleID != "" {
			direct := s.pick("JSON_CONTAINS(u.role_ids,JSON_QUOTE(?))", "u.role_ids::jsonb @> jsonb_build_array(?::text)")
			indirect := s.pick("JSON_CONTAINS(g.role_ids,JSON_QUOTE(?))", "g.role_ids::jsonb @> jsonb_build_array(?::text)")
			filter = "(" + direct + " OR EXISTS (SELECT 1 FROM af_identity_user_group_members m JOIN af_identity_user_groups g ON g.tenant_id=m.tenant_id AND g.id=m.group_id AND g.enabled=TRUE WHERE m.tenant_id=u.tenant_id AND m.user_id=u.id AND " + indirect + "))"
			args = []any{input.TenantID, input.ExcludeUserID, input.RoleID, input.RoleID}
		}
		rows, err := tx.QueryContext(ctx, s.bind("SELECT u.id FROM af_identity_users u WHERE u.tenant_id=? AND u.id<>? AND u.enabled=TRUE AND "+filter+" ORDER BY u.id LIMIT 21"), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			out.UserIDs = append(out.UserIDs, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(out.UserIDs) > c.MaxApprovalCandidates {
			return problem(422, "approval_candidate_budget", "审批候选人超过20名")
		}
		if input.RoleID != "" {
			for _, id := range out.UserIDs {
				user, err := scanUser(tx.QueryRowContext(ctx, s.bind("SELECT "+userColumns+" FROM af_identity_users WHERE tenant_id=? AND id=?"), input.TenantID, id))
				if err != nil {
					return err
				}
				roles, err := s.effectiveRoleIDs(ctx, tx, user)
				if err != nil {
					return err
				}
				if !slices.Contains(roles, input.RoleID) {
					return problem(409, "approval_selector_changed", "审批候选人的有效角色已改变")
				}
			}
		}
		return nil
	})
	return out, err
}
