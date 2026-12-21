package identity_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLDiscardPolicyDraft(t *testing.T) { testDiscardPolicyDraft(t, "mysql") }

func TestPostgreSQLDiscardPolicyDraft(t *testing.T) { testDiscardPolicyDraft(t, "postgresql") }

func testDiscardPolicyDraft(t *testing.T, driver string) {
	f := newGroupFixtureDB(t, driver)
	member := f.login(f.seedUsers(1)[0].Username)
	const policyPath = "/metadata/admin/policy"
	const path = policyPath + "/draft"
	current := f.policy()
	f.check(f.request("DELETE", path, &f.admin, current.ETag, nil), 404)
	// Saving an identical policy still produces a discardable draft.
	save := f.request("PUT", policyPath, &f.admin, current.ETag, current.Current)
	f.check(save, 200)
	draft := groupDecode[c.PolicyRecord](t, save)
	if !draft.CanDiscardDraft || draft.Draft == nil {
		t.Fatal("saved draft did not advertise discard")
	}
	f.check(f.request("DELETE", path, &member, draft.ETag, nil), 403)
	f.check(f.request("DELETE", path, &f.admin, "", nil), 428)
	f.check(f.request("DELETE", path, &f.admin, current.ETag, nil), 412)
	f.check(f.request("GET", "/metadata/auth/session", &member, "", nil), 200)
	trigger := "policy_discard_" + strings.ReplaceAll(c.NewID(), "-", "")
	create := "CREATE TRIGGER " + trigger + " BEFORE INSERT ON af_identity_audit FOR EACH ROW " +
		"BEGIN IF NEW.operation='policy.discard_draft' AND NEW.tenant_id='" + f.tenant +
		"' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture audit failure'; END IF; END"
	drop := "DROP TRIGGER IF EXISTS " + trigger
	if driver == "postgresql" {
		// Force the same audit write to fail, scoped to this generated tenant.
		create = "ALTER TABLE af_identity_audit ADD CONSTRAINT " + trigger +
			" CHECK (operation<>'policy.discard_draft' OR tenant_id<>'" + f.tenant + "') NOT VALID"
		drop = "ALTER TABLE af_identity_audit DROP CONSTRAINT IF EXISTS " + trigger
	}
	if _, err := f.db.Exec(create); err != nil {
		t.Fatal(err)
	}
	defer f.db.Exec(drop)
	f.check(f.request("DELETE", path, &f.admin, draft.ETag, nil), 503)
	if !reflect.DeepEqual(f.policy(), draft) {
		t.Fatal("failed discard changed the draft or current policy")
	}
	if _, err := f.db.Exec(drop); err != nil {
		t.Fatal(err)
	}
	response := f.request("DELETE", path, &f.admin, draft.ETag, nil)
	f.check(response, 200)
	after := groupDecode[c.PolicyRecord](t, response)
	if after.Draft != nil || after.CanDiscardDraft || after.State != current.State || !reflect.DeepEqual(after.Current, current.Current) ||
		after.ETag == draft.ETag || response.Header().Get("ETag") != `"`+after.ETag+`"` || !reflect.DeepEqual(after, f.policy()) {
		t.Fatal("discard did not return the retained current policy with a fresh token")
	}
	f.check(f.request("POST", policyPath+"/publish", &f.admin, draft.ETag, nil), 412)
	f.check(f.request("DELETE", path, &f.admin, draft.ETag, nil), 412)
	f.check(f.request("DELETE", path, &f.admin, after.ETag, nil), 404)
	f.check(f.request("GET", "/metadata/auth/session", &member, "", nil), 200)
	var events int
	if err := f.db.QueryRow(fixtureSQL(f.db, "SELECT COUNT(*) FROM af_identity_audit WHERE tenant_id=? AND actor_id=? AND target_id=? AND operation='policy.discard_draft'"), f.tenant, f.admin.session.User.ID, f.tenant).Scan(&events); err != nil || events != 1 {
		t.Fatalf("discard audit count %d, err %v", events, err)
	}
}

func TestMySQLPolicySaveRejectsInFlightFieldRetirement(t *testing.T) {
	testPolicySaveRejectsInFlightFieldRetirement(t, "mysql")
}

func TestPostgreSQLPolicySaveRejectsInFlightFieldRetirement(t *testing.T) {
	testPolicySaveRejectsInFlightFieldRetirement(t, "postgresql")
}

func testPolicySaveRejectsInFlightFieldRetirement(t *testing.T, driver string) {
	f := newGroupFixtureDB(t, driver)
	t.Cleanup(func() {
		for _, table := range []string{"af_meta_tenant_guards", "af_meta_publications", "af_meta_definitions"} {
			if _, err := f.db.Exec(fixtureSQL(f.db, "DELETE FROM "+table+" WHERE tenant_id=?"), f.tenant); err != nil {
				t.Error(err)
			}
		}
	})
	role := f.seedRoles(1)[0]
	field := c.NewID()
	d := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: "退役测试",
		Schema: &c.Schema{Properties: []c.Property{{ID: field, DataType: "string"}}}}
	current, _ := json.Marshal(d)
	d.Schema.Properties[0].Deprecated = true
	candidate, _ := json.Marshal(d)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(fixtureSQL(f.db, query), args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,current_json,current_digest,status) VALUES (?,?,?,?,?,?,?,?,?,'active')",
		d.ID, f.tenant, d.CategoryID, d.GroupID, d.Kind, d.Name, []byte(d.Name), string(current), strings.Repeat("a", 64))
	publication := c.NewID()
	exec("INSERT INTO af_meta_publications (id,tenant_id,definition_id,candidate_json,candidate_digest,previous_digest,status,error_text) VALUES (?,?,?,?,?,?,'preparing','')",
		publication, f.tenant, d.ID, string(candidate), strings.Repeat("b", 64), strings.Repeat("a", 64))
	exec("INSERT INTO af_meta_tenant_guards (tenant_id,publication_id) VALUES (?,?)", f.tenant, publication)
	policy := f.policy()
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{RoleID: role, Effect: "allow", Operation: "instance.read", ResourceID: d.ID, ReadFields: []string{field}})
	response := f.request("PUT", "/metadata/admin/policy", &f.admin, policy.ETag, policy.Current)
	f.check(response, 409)
	if failure := groupDecode[c.Error](t, response); failure.Code != "field_retirement_in_progress" {
		t.Fatalf("unexpected policy error: %+v", failure)
	}
	exec("UPDATE af_meta_tenant_guards SET publication_id='' WHERE tenant_id=?", f.tenant)
	f.check(f.request("PUT", "/metadata/admin/policy", &f.admin, policy.ETag, policy.Current), 200)
}

func TestMySQLCallablePoliciesBindTypeTenantAndRecheckRevocation(t *testing.T) {
	testCallablePoliciesBindTypeTenantAndRecheckRevocation(t, "mysql")
}

func TestPostgreSQLCallablePoliciesBindTypeTenantAndRecheckRevocation(t *testing.T) {
	testCallablePoliciesBindTypeTenantAndRecheckRevocation(t, "postgresql")
}

func testCallablePoliciesBindTypeTenantAndRecheckRevocation(t *testing.T, driver string) {
	f := newGroupFixtureDB(t, driver)
	defer func() {
		for _, table := range []string{"af_identity_user_group_members", "af_identity_user_groups", "af_identity_sessions", "af_identity_audit", "af_identity_users", "af_identity_roles", "af_identity_tenants", "af_meta_definitions"} {
			if _, err := f.db.Exec(fixtureSQL(f.db, "DELETE FROM "+table+" WHERE tenant_id=?"), f.tenant); err != nil {
				t.Error(err)
			}
		}
	}()
	roleID := f.seedRoles(1)[0]
	worker := f.seedUsers(1)[0]
	roles, _ := json.Marshal([]string{roleID})
	if _, err := f.db.Exec(fixtureSQL(f.db, "UPDATE af_identity_users SET role_ids=? WHERE tenant_id=? AND id=?"), string(roles), f.tenant, worker.ID); err != nil {
		t.Fatal(err)
	}
	seed := func(kind c.Kind, tenant, status string) c.Definition {
		d := c.Definition{ID: c.NewID(), TenantID: tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: kind, Name: "调用权限-" + c.NewID()}
		if kind == c.KindFunction {
			d.Function = &c.Callable{SideEffects: "none"}
		} else {
			d.Action = &c.Callable{SideEffects: "none"}
		}
		raw, _ := json.Marshal(d)
		if _, err := f.db.Exec(fixtureSQL(f.db, "INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key,current_json,current_digest,status) VALUES (?,?,?,?,?,?,?,?,?,?)"), d.ID, tenant, d.CategoryID, d.GroupID, kind, d.Name, []byte(d.Name), string(raw), strings.Repeat("a", 64), status); err != nil {
			t.Fatal(err)
		}
		return d
	}
	function := seed(c.KindFunction, f.tenant, "active")
	action := seed(c.KindAction, f.tenant, "active")
	draftFunction := seed(c.KindFunction, f.tenant, "draft")
	validDraft := seed(c.KindFunction, f.tenant, "draft")
	if _, err := f.db.Exec(fixtureSQL(f.db, "UPDATE af_meta_definitions SET draft_json=current_json,draft_digest=current_digest,current_json=NULL,current_digest='' WHERE tenant_id=? AND id=?"), f.tenant, validDraft.ID); err != nil {
		t.Fatal(err)
	}
	foreign := seed(c.KindFunction, "foreign-"+c.NewID(), "active")
	defer f.db.Exec(fixtureSQL(f.db, "DELETE FROM af_meta_definitions WHERE tenant_id=? AND id=?"), foreign.TenantID, foreign.ID)
	functionRequest := c.AuthorizationRequest{Operation: "function.invoke", ResourceID: function.ID, Kind: c.KindFunction}
	actionRequest := c.AuthorizationRequest{Operation: "action.invoke", ResourceID: action.ID, Kind: c.KindAction}
	f.expectDecision(worker, functionRequest, false)
	f.expectDecision(worker, actionRequest, false)
	policy := f.policy()
	for operation, ids := range map[string][]string{"function.invoke": {action.ID, draftFunction.ID, foreign.ID, c.NewID()}, "action.invoke": {function.ID}} {
		for _, id := range ids {
			candidate := c.PermissionPolicy{Rules: append([]c.PermissionRule{}, policy.Current.Rules...)}
			candidate.Rules = append(candidate.Rules, c.PermissionRule{ID: c.NewID(), RoleID: roleID, Effect: "allow", Operation: operation, ResourceID: id})
			f.check(f.request("PUT", "/metadata/admin/policy", &f.admin, policy.ETag, candidate), 422)
		}
	}
	grant := c.PermissionRule{ID: c.NewID(), RoleID: roleID, Effect: "allow", Operation: "function.invoke", ResourceID: function.ID}
	draftGrant := c.PermissionRule{ID: c.NewID(), RoleID: roleID, Effect: "allow", Operation: "function.invoke", ResourceID: validDraft.ID}
	candidate := c.PermissionPolicy{Rules: append(append([]c.PermissionRule{}, policy.Current.Rules...), grant, draftGrant)}
	w := f.request("PUT", "/metadata/admin/policy", &f.admin, policy.ETag, candidate)
	f.check(w, 200)
	draft := groupDecode[c.PolicyRecord](t, w)
	if _, err := f.db.Exec(fixtureSQL(f.db, "UPDATE af_meta_definitions SET status='draft' WHERE tenant_id=? AND id=?"), f.tenant, function.ID); err != nil {
		t.Fatal(err)
	}
	f.check(f.request("POST", "/metadata/admin/policy/publish", &f.admin, draft.ETag, nil), 422)
	if _, err := f.db.Exec(fixtureSQL(f.db, "UPDATE af_meta_definitions SET status='active' WHERE tenant_id=? AND id=?"), f.tenant, function.ID); err != nil {
		t.Fatal(err)
	}
	f.check(f.request("POST", "/metadata/admin/policy/publish", &f.admin, draft.ETag, nil), 200)
	f.expectDecision(worker, functionRequest, true)
	f.expectDecision(worker, c.AuthorizationRequest{Operation: "function.invoke", ResourceID: validDraft.ID, Kind: c.KindFunction}, true)
	f.expectDecision(worker, actionRequest, false)
	// Caller-supplied kind cannot turn a Function grant into Action execution.
	invalid := functionRequest
	invalid.Kind = c.KindAction
	if _, err := f.store.Authorize(context.Background(), c.Principal{TenantID: f.tenant, Subject: worker.ID}, invalid); err == nil {
		t.Fatal("wrong callable kind accepted")
	}
	// Publishing the prior policy revokes the call without an allow cache.
	current := f.policy()
	w = f.request("PUT", "/metadata/admin/policy", &f.admin, current.ETag, policy.Current)
	f.check(w, 200)
	draft = groupDecode[c.PolicyRecord](t, w)
	f.check(f.request("POST", "/metadata/admin/policy/publish", &f.admin, draft.ETag, nil), 200)
	f.expectDecision(worker, functionRequest, false)
	before := f.policy()
	if err := f.store.Bootstrap(context.Background(), f.tenant, "admin", groupTestPassword); err != nil {
		t.Fatal(err)
	}
	after := f.policy()
	if before.ETag != after.ETag || before.State != after.State || len(before.Current.Rules) != len(after.Current.Rules) {
		t.Fatal("bootstrap widened existing tenant permissions")
	}
	management := c.PermissionRule{ID: c.NewID(), RoleID: roleID, Effect: "allow", Operation: "definition.read", ResourceID: action.ID}
	candidate = c.PermissionPolicy{Rules: append(append([]c.PermissionRule{}, after.Current.Rules...), management)}
	f.check(f.request("PUT", "/metadata/admin/policy", &f.admin, after.ETag, candidate), 200)
	ctx := context.Background()
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if found, err := f.store.HasDeletionPolicyReference(ctx, tx, f.tenant, action.ID, action.Kind, true); err != nil || !found {
		t.Fatalf("draft management grant must block deletion: found=%t err=%v", found, err)
	}
	if found, err := f.store.HasCallablePolicyReference(ctx, tx, f.tenant, action.ID, action.Kind, true); err != nil || found {
		t.Fatalf("draft management grant must not block disable: found=%t err=%v", found, err)
	}
}
