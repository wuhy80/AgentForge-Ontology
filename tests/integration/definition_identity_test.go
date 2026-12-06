package integration_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func verifyDefinitionStableID(t *testing.T, ctx context.Context, client *publicSecurityHTTP, db *sql.DB, base, tenant string, publish func(c.Definition) c.CurrentDefinition) {
	current := publish(c.Definition{Kind: c.KindEnum, Name: "稳定标识选项", Enum: &c.Enum{Values: []c.EnumValue{{Code: "x", Label: "甲"}}}})
	id := current.Definition.ID
	spelling := strings.ToUpper(id)
	var found string
	err := db.QueryRowContext(ctx, "SELECT id FROM af_meta_definitions WHERE tenant_id=? AND id=?", tenant, spelling).Scan(&found)
	if err == sql.ErrNoRows {
		spelling = id // A binary deployment accepts the exact stored spelling.
	} else if err != nil || found != id {
		t.Fatalf("cannot resolve fixture identity: %v", err)
	}
	base += "/metadata/definitions/"
	path := base + spelling
	match := map[string]string{"If-Match": `"` + current.ETag + `"`}
	draft := current.Definition
	draft.ID, draft.Name = spelling, "稳定标识修改"
	other := draft
	other.ID = c.NewID()
	client.request("PUT", path+"/draft", other, match, 400, nil)
	var saved c.CurrentDefinition
	headers := client.request("PUT", path+"/draft", draft, match, 200, &saved)
	if saved.Definition.ID != id {
		t.Fatal("draft adopted the request spelling")
	}
	match["If-Match"] = headers.Get("ETag")
	var impact c.DefinitionDependencyImpact
	client.request("GET", path+"/dependencies?view=draft", nil, nil, 200, &impact)
	if impact.Definition.ID != id {
		t.Fatal("dependency report lost stored identity")
	}
	if spelling != id {
		// Exercise re-saving an older persisted draft before its first publish.
		raw, err := json.Marshal(draft)
		if err != nil {
			t.Fatal(err)
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(raw))
		if _, err := db.ExecContext(ctx, "UPDATE af_meta_definitions SET draft_json=?,draft_digest=? WHERE tenant_id=? AND id=?", raw, digest, tenant, id); err != nil {
			t.Fatal(err)
		}
		match["If-Match"] = `"` + digest + `"`
		for _, op := range []string{"/preview", "/publish"} {
			var failure c.Error
			client.request("POST", path+op, nil, match, 409, &failure)
			if failure.Code != "draft_identity_mismatch" {
				t.Fatalf("unexpected legacy draft result: %s", failure.Code)
			}
		}
		headers = client.request("PUT", base+id+"/draft", draft, match, 200, &saved)
		if saved.Definition.ID != id {
			t.Fatal("re-save did not recover the stable identity")
		}
		match["If-Match"] = headers.Get("ETag")
	}
	var publication c.Publication
	client.request("POST", path+"/publish", nil, match, 200, &publication)
	if publication.DefinitionID != id || publication.Status != "succeeded" {
		t.Fatal("publication lost stored identity")
	}
	draft.Name = "待放弃修改"
	headers = client.request("PUT", path+"/draft", draft, match, 200, nil)
	client.request("DELETE", path+"/draft", nil, map[string]string{"If-Match": headers.Get("ETag")}, 204, nil)
	var dependent c.CurrentDefinition
	client.request("POST", strings.TrimSuffix(base, "/"), c.Definition{Kind: c.KindSchema, Name: "选项引用草稿", CategoryID: draft.CategoryID, GroupID: draft.GroupID,
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{Name: "选项", DataType: "string", EnumID: id}}}}, nil, 201, &dependent)
	var blocked c.Error
	client.request("GET", path+"/disable-preview", nil, match, 409, &blocked)
	if blocked.Code != "definition_in_use" {
		t.Fatalf("unexpected dependency result: %s", blocked.Code)
	}
	client.request("DELETE", base+dependent.Definition.ID, nil, map[string]string{"If-Match": `"` + dependent.ETag + `"`}, 204, nil)
	var preview c.CallableLifecyclePreview
	client.request("GET", path+"/disable-preview", nil, match, 200, &preview)
	if preview.DefinitionID != id {
		t.Fatal("lifecycle preview lost stored identity")
	}
	client.request("POST", path+"/disable", nil, match, 200, nil)
	client.request("POST", path+"/restore", nil, match, 200, nil)
	client.request("POST", path+"/disable", nil, match, 200, nil)
	client.request("DELETE", path, nil, match, 204, nil)
	var events int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM af_meta_outbox WHERE tenant_id=? AND BINARY object_id=?
		AND event_type IN ('definition.draft_discarded','definition.disabled','definition.restored','definition.deleted')`, tenant, id).Scan(&events)
	if err != nil || events != 5 {
		t.Fatalf("lifecycle audit recorded %d events for the stored identity: %v", events, err)
	}
}
