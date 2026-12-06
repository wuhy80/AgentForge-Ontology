package integration_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyLinkDeletionRollback(t *testing.T, ctx context.Context, client *publicSecurityHTTP, db *sql.DB, definitionURL func(string) string, link, source, target c.CurrentDefinition) {
	t.Helper()
	t.Logf("verifying deletion audit rollback and replay for %s", link.Definition.Name)
	id, tenant := link.Definition.ID, link.Definition.TenantID
	path := definitionURL(id)
	match := map[string]string{"If-Match": `"` + link.ETag + `"`}
	check := func(wantRefs, wantEvents int) {
		t.Helper()
		var refs, events int
		err := db.QueryRowContext(ctx, `SELECT
 (SELECT COUNT(*) FROM af_meta_dependencies WHERE tenant_id=? AND source_id=? AND target_id IN (?,?)),
 (SELECT COUNT(*) FROM af_meta_outbox WHERE tenant_id=? AND object_id=? AND event_type='definition.deleted')`,
			tenant, id, source.Definition.ID, target.Definition.ID, tenant, id).Scan(&refs, &events)
		if err != nil || refs != wantRefs || events != wantEvents {
			t.Fatalf("unexpected Link deletion references=%d events=%d err=%v", refs, events, err)
		}
	}
	trigger := "link_delete_" + strings.ReplaceAll(c.NewID(), "-", "")
	if _, err := db.ExecContext(ctx, "CREATE TRIGGER "+trigger+" BEFORE INSERT ON af_meta_outbox FOR EACH ROW "+
		"BEGIN IF NEW.object_id='"+id+"' AND NEW.event_type='definition.deleted' THEN "+
		"SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture audit unavailable'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := db.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+trigger); err != nil {
			t.Error(err)
		}
	}()
	client.request("GET", path+"/delete-preview", nil, match, 204, nil)
	client.request("DELETE", path, nil, match, 500, nil)
	check(2, 0)
	var retained c.CurrentDefinition
	client.request("GET", path, nil, nil, 200, &retained)
	if retained.Status != "disabled" || retained.ETag != link.ETag || retained.Definition.ID != id {
		t.Fatal("audit failure did not retain the disabled Link and its original ETag")
	}
	for _, endpoint := range []c.CurrentDefinition{source, target} {
		var blocked c.Error
		client.request("POST", definitionURL(endpoint.Definition.ID)+"/disable", nil, map[string]string{"If-Match": `"` + endpoint.ETag + `"`}, 409, &blocked)
		if blocked.Code != "definition_in_use" {
			t.Fatal("Link deletion rollback lost the endpoint blocker")
		}
	}
	if _, err := db.ExecContext(ctx, "DROP TRIGGER "+trigger); err != nil {
		t.Fatal(err)
	}
	client.request("DELETE", path, nil, match, 204, nil)
	client.request("DELETE", path, nil, match, 204, nil)
	check(0, 1)
}
