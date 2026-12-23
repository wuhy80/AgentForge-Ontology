package data

import (
	"context"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLLifecycleAdmission(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	d.Schema.Lifecycle = lifecycleDeclaration()
	f := newPGAdditionClient(t, engine, d)
	makeRequest := func(d c.Definition) c.PrepareRequest {
		return c.PrepareRequest{OperationID: c.NewID(), Definition: d, Digest: digest(d)}
	}
	base := "/data/schemas/" + d.ID
	capabilities := func(want string) {
		t.Helper()
		view := mutationDecode[c.WriteCapabilities](t, f.call("GET", base+"/write-capabilities", nil, "", 200))
		if len(view.Operations) != 8 || view.SchemaID != d.ID {
			t.Fatal("missing capability summary")
		}
		for _, op := range view.Operations {
			if op.Allowed != (want == "") || op.Reason != want {
				t.Fatalf("%s allowed=%v reason=%s, want reason=%q", op.Name, op.Allowed, op.Reason, want)
			}
		}
		if want != "" && (len(view.MatchModes) > 0 || view.OverwriteAllowed) {
			t.Fatal("unavailable schema advertised upsert")
		}
	}
	for _, kind := range []string{"approval", "routing"} {
		t.Run(kind, func(t *testing.T) {
			bad := cloneMigrationDefinition(d)
			code := "invalid_lifecycle_approval"
			if kind == "approval" {
				bad.Schema.Lifecycle.Stages[1].Approval = &c.LifecycleApproval{}
			} else {
				code = "invalid_lifecycle_routing"
				bad.Schema.Lifecycle.Stages[1].Routing = &c.LifecycleRouting{}
			}
			req := makeRequest(bad)
			f.publish("preview", req, 422, code)
			f.publish("prepare", req, 422, code)
			f.current.Store(&c.CurrentDefinition{Definition: bad, ETag: req.Digest, Status: "active"})
			read := f.call("GET", base+"/instances/"+c.NewID()+"/lifecycle", nil, "", 422)
			if mutationDecode[c.Error](t, read).Code != code {
				t.Fatal("unavailable lifecycle reached record lookup")
			}
			capabilities(code)
		})
	}
	// Valid conditional branches can be published on the first managed table.
	l := d.Schema.Lifecycle
	back := c.NewID()
	l.Stages[1].Routing = &c.LifecycleRouting{
		Branches:            []c.LifecycleBranch{{When: c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}, TransitionID: lifecycleFinishMove}},
		DefaultTransitionID: back,
	}
	l.Transitions = append(l.Transitions, c.LifecycleTransition{ID: back, Name: "退回", From: lifecycleReviewStage, To: lifecycleDraftStage})
	approve, reject := c.NewID(), c.NewID()
	l.Stages[2].Approval = &c.LifecycleApproval{AssigneeRoleID: c.NewID(), Mode: "all", ApproveTransitionID: approve, ReturnTransitionID: reject}
	l.Transitions = append(l.Transitions,
		c.LifecycleTransition{ID: approve, Name: "确认结案", From: lifecycleDoneStage, To: lifecycleDraftStage},
		c.LifecycleTransition{ID: reject, Name: "重新审核", From: lifecycleDoneStage, To: lifecycleReviewStage})
	req := makeRequest(d)
	f.current.Store(&c.CurrentDefinition{Definition: d, ETag: req.Digest, Status: "active"})
	capabilities("mapping_unavailable")
	f.publish("prepare", req, 200, "prepared")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := engine.DB().ExecContext(ctx, "DROP TABLE IF EXISTS public."+pgManagedIdent(tableName(d.ID))); err != nil {
			t.Error(err)
		}
		if _, err := engine.DB().ExecContext(ctx, "DELETE FROM af_data_gates WHERE tenant_id=$1 AND definition_id=$2", d.TenantID, d.ID); err != nil {
			t.Error(err)
		}
	})
	capabilities("mapping_unavailable")
	f.activate(req)
	capabilities("")
	// A structural migration cannot introduce, edit, or drop a lifecycle.
	changed := cloneMigrationDefinition(d)
	changed.Schema.Lifecycle = nil
	changed.Schema.Properties = append(changed.Schema.Properties, c.Property{ID: c.NewID(), Name: "备注", DataType: "string", Nullable: true})
	upgrade := makeRequest(changed)
	upgrade.PreviousDigest = req.Digest
	f.publish("preview", upgrade, 422, "unsupported_migration")
	f.publish("prepare", upgrade, 422, "unsupported_migration")
	capabilities("")
}
