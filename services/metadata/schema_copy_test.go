package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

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
		if h.authorizeSchemaCopy(context.Background(), c.Principal{}, previous, current) == nil {
			t.Fatal("copy accepted an inaccessible source")
		}
	}
	decision = c.Decision{Allow: true, ReadFields: []string{"source"}}
	if err := h.authorizeSchemaCopy(context.Background(), c.Principal{}, previous, current); err != nil {
		t.Fatal(err)
	}
}
