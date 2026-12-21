package identity_test

import (
	"context"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLApprovalCandidateSelectors(t *testing.T) { testApprovalCandidateSelectors(t, "mysql") }

func TestPostgreSQLApprovalCandidateSelectors(t *testing.T) {
	testApprovalCandidateSelectors(t, "postgresql")
}

func testApprovalCandidateSelectors(t *testing.T, driver string) {
	f := newGroupFixtureDB(t, driver)
	users := f.seedUsers(22)
	roles := f.seedRoles(1)
	if _, err := f.db.Exec(fixtureSQL(f.db, "UPDATE af_identity_users SET role_ids=? WHERE tenant_id=? AND id=?"), `["`+roles[0]+`"]`, f.tenant, users[0].ID); err != nil {
		t.Fatal(err)
	}
	group := f.createGroup(c.UserGroupInput{Name: "审批组", Enabled: true, RoleIDs: roles, UserIDs: []string{users[1].ID, users[2].ID}})
	input := c.ApprovalCandidateRequest{TenantID: f.tenant, RoleID: roles[0], ExcludeUserID: users[2].ID}
	result, err := f.store.ResolveApprovalCandidates(context.Background(), input)
	if err != nil || len(result.UserIDs) != 2 || !slices.Contains(result.UserIDs, users[0].ID) || !slices.Contains(result.UserIDs, users[1].ID) {
		t.Fatalf("effective roles not used: %v %v", result, err)
	}
	input.RoleID = ""
	input.UserGroupID = group.ID
	result, err = f.store.ResolveApprovalCandidates(context.Background(), input)
	if err != nil || len(result.UserIDs) != 1 || result.UserIDs[0] != users[1].ID {
		t.Fatal("group selector failed")
	}
	change := groupInput(group)
	change.Enabled = false
	group = f.updateGroup(group, change)
	if _, err = f.store.ResolveApprovalCandidates(context.Background(), input); err == nil {
		t.Fatal("disabled group accepted")
	}
	input.UserGroupID = ""
	input.RoleID = roles[0]
	result, err = f.store.ResolveApprovalCandidates(context.Background(), input)
	if err != nil || len(result.UserIDs) != 1 || result.UserIDs[0] != users[0].ID {
		t.Fatal("disabled group retained effective role")
	}
	change.Enabled = true
	change.UserIDs = nil
	for _, user := range users {
		change.UserIDs = append(change.UserIDs, user.ID)
	}
	group = f.updateGroup(group, change)
	input.RoleID = ""
	input.UserGroupID = group.ID
	input.ExcludeUserID = ""
	if _, err = f.store.ResolveApprovalCandidates(context.Background(), input); err == nil {
		t.Fatal("over-budget candidate pool silently truncated")
	}
	input.TenantID = "different-tenant"
	if _, err = f.store.ResolveApprovalCandidates(context.Background(), input); err == nil {
		t.Fatal("cross-tenant selector resolved")
	}
}
