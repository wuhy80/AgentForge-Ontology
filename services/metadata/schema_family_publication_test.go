package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestSchemaFamilyMetadataKeepsLegacyPlanEncoding(t *testing.T) {
	id := c.NewID()
	f := schemaFamilyPublication{
		rootDraft: "target",
		manifest:  c.SchemaFamilyMigration{OperationID: c.NewID(), RootID: id, Members: []c.SchemaFamilyMigrationMember{{OperationID: c.NewID(), Previous: c.CurrentDefinition{ETag: "previous", Status: "active"}, Definition: c.Definition{ID: id, TenantID: "tenant"}, Digest: "target"}}},
	}
	want := familyHash([]any{"schema-family-addition-v1", "tenant", id, "target", []any{id, "previous", "active", "target"}})
	if got := schemaFamilyPlanETag(f); got != want {
		t.Fatalf("legacy plan changed: got %s want %s", got, want)
	}
	if c.SchemaFamilyManifestDigest(id, f.manifest.Members, "") != c.SchemaFamilyManifestDigest(id, f.manifest.Members) {
		t.Fatal("legacy manifest changed with empty kind")
	}
	raw, _ := json.Marshal(f.manifest)
	if strings.Contains(string(raw), "changeKind") {
		t.Fatal("legacy manifest no longer omits empty kind")
	}
	f.manifest.ChangeKind = c.SchemaFamilyMetadataV1
	wantMetadata := familyHash([]any{"schema-family-metadata-v1", "tenant", id, "target", c.SchemaFamilyMetadataV1, []any{id, "previous", "active", "target"}})
	if schemaFamilyPlanETag(f) != wantMetadata {
		t.Fatal("metadata-v1 plan encoding changed")
	}
	if schemaFamilyPlanETag(f) == want || c.SchemaFamilyManifestDigest(id, f.manifest.Members, f.manifest.ChangeKind) == c.SchemaFamilyManifestDigest(id, f.manifest.Members) {
		t.Fatal("metadata kind not bound to plan and manifest")
	}
	f.manifest.ChangeKind = c.SchemaFamilyAlterationV1
	wantAlteration := familyHash([]any{"schema-family-alteration-v1", "tenant", id, "target", c.SchemaFamilyAlterationV1, []any{id, "previous", "active", "target"}})
	if schemaFamilyPlanETag(f) != wantAlteration || wantAlteration == wantMetadata {
		t.Fatal("alteration-v1 plan kind was not bound")
	}
	for _, entry := range []struct{ kind, version string }{{c.SchemaFamilyRetirementV1, "schema-family-retirement-v1"}, {c.SchemaFamilyRemovalV1, "schema-family-removal-v1"}} {
		f.manifest.ChangeKind = entry.kind
		want := familyHash([]any{entry.version, "tenant", id, "target", entry.kind, []any{id, "previous", "active", "target"}})
		if schemaFamilyPlanETag(f) != want {
			t.Fatalf("%s did not bind its independent plan", entry.kind)
		}
	}
}

func TestSchemaFamilyMetadataRejectsDDLInAcknowledgement(t *testing.T) {
	id, operation := c.NewID(), c.NewID()
	m := c.SchemaFamilyMigration{OperationID: operation, RootID: id, ChangeKind: c.SchemaFamilyMetadataV1, Members: []c.SchemaFamilyMigrationMember{{Definition: c.Definition{ID: id}, Previous: c.CurrentDefinition{ETag: "previous"}, Digest: "target"}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, c.SchemaFamilyMigrationResult{OperationID: operation, Status: "preview", Members: []c.SchemaFamilyMemberResult{{DefinitionID: id, PreviousETag: "previous", ETag: "target", Status: "preview", Statements: []string{"ALTER TABLE unexpected"}}}})
	}))
	defer server.Close()
	h := &handler{cfg: Config{DataURL: server.URL, ServiceToken: strings.Repeat("s", 32)}, client: server.Client()}
	if _, err := h.familyDataExchange(context.Background(), "tenant", "preview", m); err == nil {
		t.Fatal("metadata operation accepted physical statements")
	}
}
