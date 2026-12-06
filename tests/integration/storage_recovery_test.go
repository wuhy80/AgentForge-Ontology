package integration_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func checkStoragePreview(t *testing.T, admin *publicSecurityHTTP, path string, current c.CurrentDefinition, status, gate string) {
	t.Helper()
	match := map[string]string{"If-Match": `"` + current.ETag + `"`}
	var result c.CallableLifecyclePreview
	headers := admin.request("GET", path+"/storage-recovery?status="+status, nil, match, 200, &result)
	if result.DefinitionID != current.Definition.ID || result.TargetStatus != status || result.StorageStatus != gate || headers.Get("ETag") != match["If-Match"] {
		t.Fatalf("unexpected storage recovery preview: %+v", result)
	}
}

func verifyStorageRecovery(t *testing.T, ctx context.Context, db *sql.DB, admin, other *publicSecurityHTTP, path, tenant string, model c.CurrentDefinition, query func(int)) {
	id := model.Definition.ID
	match := map[string]string{"If-Match": `"` + model.ETag + `"`}
	recovery := path + "/storage-recovery?status="
	preview := func(status, gate string) {
		t.Helper()
		checkStoragePreview(t, admin, path, model, status, gate)
	}
	// Data has committed its gate change when Metadata records the event.
	// Reject that write for this fixture to exercise both real failure states.
	interrupt := func(operation string) {
		t.Helper()
		trigger := "recovery_" + strings.ReplaceAll(c.NewID(), "-", "")
		if _, err := db.ExecContext(ctx, "CREATE TRIGGER "+trigger+" BEFORE INSERT ON af_meta_outbox FOR EACH ROW "+
			"BEGIN IF NEW.object_id='"+id+"' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture audit unavailable'; END IF; END"); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := db.ExecContext(ctx, "DROP TRIGGER "+trigger); err != nil {
				t.Error(err)
			}
		}()
		admin.request("POST", path+"/"+operation, nil, match, 500, nil)
	}
	preview("active", "ready")
	other.request("GET", recovery+"active", nil, match, 404, nil)
	other.request("POST", recovery+"active", nil, match, 404, nil)
	admin.request("POST", recovery+"active", nil, nil, 428, nil)
	admin.request("POST", recovery+"active", nil, map[string]string{"If-Match": `"other"`}, 412, nil)
	admin.request("POST", recovery+"draft", nil, match, 422, nil)
	interrupt("disable")
	preview("active", "lifecycle_paused")
	query(409)
	for range 2 {
		admin.request("POST", recovery+"active", nil, match, 200, nil)
	}
	preview("active", "ready")
	query(200)
	interrupt("disable")
	preview("active", "lifecycle_paused")
	admin.request("POST", path+"/disable", nil, match, 200, nil)
	var failure c.Error
	admin.request("POST", recovery+"active", nil, match, 409, &failure)
	if failure.Code != "lifecycle_state_changed" {
		t.Fatal("stale repair did not detect a changed definition state")
	}
	preview("disabled", "lifecycle_paused")
	interrupt("restore")
	preview("disabled", "ready")
	admin.request("POST", recovery+"disabled", nil, match, 200, nil)
	preview("disabled", "lifecycle_paused")
	admin.request("POST", path+"/restore", nil, match, 200, nil)
	query(200)
	var events int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM af_meta_outbox WHERE tenant_id=? AND object_id=?
		AND event_type IN ('definition.disabled','definition.restored')`, tenant, id).Scan(&events); err != nil || events != 2 {
		t.Fatalf("unexpected audited definition changes after recovery: %d err=%v", events, err)
	}
}
