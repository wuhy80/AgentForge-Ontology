package integration_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform/modelclient"
)

func newSchemaAssistantFixture(t *testing.T) (*modelclient.Config, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-CSRF-Token") != "" || r.Header.Get("Authorization") != "" {
			t.Error("schema provider received private headers")
		}
		content := `{"name":"借阅申请","properties":[{"name":"书名","dataType":"string","required":true}]}`
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"finish_reason": "stop", "message": map[string]string{"content": content},
		}}})
	}))
	t.Cleanup(provider.Close)
	return &modelclient.Config{Provider: modelclient.OpenAICompatible, BaseURL: provider.URL, Model: "schema-fixture"}, &calls
}

func verifySchemaAssistant(t *testing.T, editor, visitor *publicSecurityHTTP, base string, calls *atomic.Int32, group c.Organization) {
	t.Helper()
	path := base + "/metadata/schema-suggestions"
	var capabilities struct{ SchemaSuggestions bool }
	editor.request("GET", base+"/metadata/capabilities", nil, nil, 200, &capabilities)
	if !capabilities.SchemaSuggestions {
		t.Fatal("configured schema assistant not advertised")
	}
	input := map[string]string{"prompt": "新建图书借阅申请，书名必填"}
	editor.request("POST", path, input, map[string]string{"X-CSRF-Token": "invalid"}, 403, nil)
	visitor.request("POST", path, input, nil, 403, nil)
	if calls.Load() != 0 {
		t.Fatal("denied requests reached schema provider")
	}
	var suggestion struct {
		Name       string
		Properties []c.Property
	}
	editor.request("POST", path, input, nil, 200, &suggestion)
	if calls.Load() != 1 || suggestion.Name != "借阅申请" || len(suggestion.Properties) != 1 ||
		suggestion.Properties[0].Name != "书名" || suggestion.Properties[0].ID != "" || !suggestion.Properties[0].Required {
		t.Fatal("unexpected schema preview")
	}
	for _, suffix := range []string{"", "?view=draft"} {
		var directory struct{ Data []c.CurrentDefinition }
		editor.request("GET", base+"/metadata/definitions"+suffix, nil, nil, 200, &directory)
		for _, item := range directory.Data {
			if item.Definition.Name == suggestion.Name {
				t.Fatal("schema preview persisted a definition")
			}
		}
	}
	// Only a separate, explicit save may allocate a definition and property IDs.
	definition := c.Definition{
		Kind: c.KindSchema, Name: suggestion.Name, CategoryID: group.CategoryID, GroupID: group.ID,
		Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: suggestion.Properties},
	}
	var draft c.CurrentDefinition
	headers := editor.request("POST", base+"/metadata/definitions", definition, nil, 201, &draft)
	if draft.Definition.ID == "" || draft.Definition.Schema == nil || len(draft.Definition.Schema.Properties) != 1 || draft.Definition.Schema.Properties[0].ID == "" {
		t.Fatal("explicit save did not assign stable IDs")
	}
	draftPath := base + "/metadata/definitions/" + draft.Definition.ID
	match := map[string]string{"If-Match": headers.Get("ETag")}
	editor.request("GET", draftPath+"/delete-preview", nil, match, 204, nil)
	editor.request("DELETE", draftPath, nil, match, 204, nil)
}
