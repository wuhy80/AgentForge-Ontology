package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLLifecycleComputeEnqueue(t *testing.T) {
	testLifecycleComputeEnqueue(t, "mysql")
}

func TestPostgreSQLLifecycleComputeEnqueue(t *testing.T) {
	testLifecycleComputeEnqueue(t, "postgresql")
}

// Exercise the internal event writer independently of admission. The
// PostgreSQL public mutation gate still rejects lifecycle definitions.
func testLifecycleComputeEnqueue(t *testing.T, driver string) {
	engine := isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_MANAGED_TEST_DSN")
	db := engine.DB()
	pg := driver == "postgresql"
	bind := func(q string) string { return managedSQL(q, pg) }
	p := c.Principal{TenantID: c.NewID(), Subject: c.NewID()}
	model := testDefinition()
	model.ID, model.TenantID = c.NewID(), p.TenantID
	initial, active := c.NewID(), c.NewID()
	stage := c.LifecycleStage{ID: active, ComputeFunctionID: c.NewID(), ComputeOnUpdate: true, ComputeOnLinkCreate: true, ComputeOnLinkDelete: true}
	model.Schema.Lifecycle = &c.SchemaLifecycle{InitialStageID: initial, Stages: []c.LifecycleStage{
		{ID: initial, ComputeFunctionID: c.NewID(), ComputeOnCreate: true}, stage,
	}}
	current := c.CurrentDefinition{Definition: model, Status: "active", ETag: digest(model)}
	if pg {
		var problem *apiError
		if !errors.As(validatePostgresMutation(model), &problem) || problem.status != 422 || problem.code != "unsupported_lifecycle" {
			t.Fatal("PostgreSQL lifecycle mutations still require an explicit admission check")
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, name := range []string{"af_data_record_lifecycle_runs", "af_data_record_lifecycles", "af_data_outbox"} {
			if _, err := db.ExecContext(ctx, bind("DELETE FROM "+name+" WHERE tenant_id=? AND schema_id=?"), p.TenantID, model.ID); err != nil {
				t.Error(err)
			}
		}
	})
	for _, tc := range []struct {
		name, kind        string
		missing, rollback bool
	}{
		{"RecordCreated", c.LifecycleCreated, false, false},
		{"RecordUpdated", c.LifecycleUpdated, false, false},
		{"LinkCreated", c.LifecycleLinkCreated, false, false},
		{"LinkDeleted", c.LifecycleLinkDeleted, false, false},
		{"MissingSession", c.LifecycleCreated, true, false},
		{"Rollback", c.LifecycleUpdated, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record, link := c.NewID(), ""
			if tc.kind == c.LifecycleLinkCreated || tc.kind == c.LifecycleLinkDeleted {
				link = c.NewID()
			}
			want := stage
			if tc.kind == c.LifecycleCreated {
				want = model.Schema.Lifecycle.Stages[0]
			} else {
				stmt := "INSERT INTO af_data_record_lifecycles (tenant_id,schema_id,entity_id,stage_id,updated_at,updated_by) VALUES (?,?,?,?," + managedNow(pg) + ",?)"
				if _, err := db.ExecContext(t.Context(), bind(stmt), p.TenantID, model.ID, record, active, p.Subject); err != nil {
					t.Fatal(err)
				}
			}
			fingerprint := sessionFingerprint(c.NewID())
			state, code := "pending", ""
			if tc.missing {
				fingerprint, state, code = "", "failed", "browser_session_required"
			}
			ctx := context.WithValue(t.Context(), mutationFingerprintKey{}, fingerprint)
			abort := errors.New("rollback after enqueue")
			var id string
			err := engine.WithTx(ctx, func(tx *sql.Tx) error {
				if err := emitLifecycleMutation(ctx, tx, p, current, record, tc.kind, link, pg); err != nil {
					return err
				}
				var payload []byte
				var saved, status, failure string
				var expires, created time.Time
				query := `SELECT r.id,o.payload,q.fingerprint,q.status,q.failure_code,q.expires_at,r.created_at
     FROM af_data_record_lifecycle_runs r
     JOIN af_data_outbox o ON r.id=o.id AND o.tenant_id=r.tenant_id AND o.schema_id=r.schema_id AND o.entity_id=r.entity_id AND o.event_type=r.event_type
     JOIN af_data_lifecycle_computations q ON q.id=r.id
     WHERE r.tenant_id=? AND r.schema_id=? AND r.entity_id=? AND r.actor=? AND r.event_type=?`
				if err := tx.QueryRowContext(ctx, bind(query), p.TenantID, model.ID, record, p.Subject, tc.kind).Scan(&id, &payload, &saved, &status, &failure, &expires, &created); err != nil {
					return err
				}
				var event c.RecordTransitionEvent
				if json.Unmarshal(payload, &event) != nil || event.RunID != id || !uuidPattern.MatchString(id) || event.ActorID != p.Subject ||
					event.EventType != tc.kind || event.LinkID != link || event.ToStageID != want.ID || event.ComputeFunctionID != want.ComputeFunctionID ||
					saved != fingerprint || status != state || failure != code || expires.Sub(created) < 15*time.Minute-time.Second || expires.Sub(created) > 16*time.Minute {
					return errors.New("event, outbox and computation are inconsistent")
				}
				if tc.rollback {
					return abort
				}
				return nil
			})
			if tc.rollback && !errors.Is(err, abort) || !tc.rollback && err != nil {
				t.Fatalf("enqueue: %v", err)
			}
			for _, name := range []string{"af_data_record_lifecycle_runs", "af_data_outbox", "af_data_lifecycle_computations"} {
				var found bool
				if err := db.QueryRowContext(ctx, bind("SELECT EXISTS(SELECT 1 FROM "+name+" WHERE id=?)"), id).Scan(&found); err != nil || found == tc.rollback {
					t.Fatalf("%s did not follow commit or rollback", name)
				}
			}
		})
	}
}
