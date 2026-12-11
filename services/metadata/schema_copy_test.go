package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestSchemaDropRequiresWholeColumnWrite(t *testing.T) {
	candidate := validSchema()
	existing, _ := json.Marshal(candidate)
	field := candidate.Schema.Properties[0].ID
	candidate.Schema.DroppedFieldIDs = []string{field}
	prior := sql.NullString{String: string(existing), Valid: true}
	var decision c.Decision
	h := &handler{cfg: Config{Authorizer: authorizerFunc(func(_ context.Context, _ c.Principal, r c.AuthorizationRequest) (c.Decision, error) {
		if r.Operation != "instance.patch" || r.ResourceID != candidate.ID {
			t.Fatal("checked wrong scope for drop")
		}
		return decision, nil
	})}}
	for _, decision = range []c.Decision{{Allow: true, WriteFields: []string{"other"}}, {Allow: true, WriteFields: []string{"*"}, RowFilter: &c.Expression{}}, {Allow: true, WriteFields: []string{"*"}, NewRowFilter: &c.Expression{}}} {
		if h.authorizeSchemaDataChange(t.Context(), c.Principal{}, prior, candidate) == nil {
			t.Fatal("restricted actor could erase an entire column")
		}
	}
	decision = c.Decision{Allow: true, WriteFields: []string{field}}
	if err := h.authorizeSchemaDataChange(t.Context(), c.Principal{}, prior, candidate); err != nil {
		t.Fatal(err)
	}
}

func TestSchemaCopyRequiresUnrestrictedSourceRead(t *testing.T) {
	current := validSchema()
	source := current.Schema.Properties[0]
	source.ID = "source"
	current.Schema.Properties[0] = source
	oldJSON, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	target := source
	target.ID, target.BackfillFromFieldID = "target", source.ID
	current.Schema.Properties = append(current.Schema.Properties, target)
	var decision c.Decision
	h := &handler{cfg: Config{Authorizer: authorizerFunc(func(_ context.Context, _ c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if req.Operation != "instance.read" {
			t.Fatalf("unexpected operation %s", req.Operation)
		}
		return decision, nil
	})}}
	previous := sql.NullString{String: string(oldJSON), Valid: true}
	for _, denied := range []c.Decision{
		{Allow: true, ReadFields: []string{"target"}},
		{Allow: true, ReadFields: []string{"*"}, RowFilter: &c.Expression{}},
	} {
		decision = denied
		if h.authorizeSchemaDataChange(context.Background(), c.Principal{}, previous, current) == nil {
			t.Fatal("copy accepted an inaccessible source")
		}
	}
	decision = c.Decision{Allow: true, ReadFields: []string{"source"}}
	if err := h.authorizeSchemaDataChange(context.Background(), c.Principal{}, previous, current); err != nil {
		t.Fatal(err)
	}
}
