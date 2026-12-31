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

const bundlePrompt = "为图书、读者、借阅状态和借阅关系设计模型"
const bundleFixture = `{
 "schemas":[{"name":"馆藏图书","properties":[{"name":"状态","dataType":"string","required":true,"enumName":"借阅状态"}]},
            {"name":"图书读者","properties":[{"name":"姓名","dataType":"string","required":true}]}],
 "enums":[{"name":"借阅状态","items":[{"code":"available","label":"可借"},{"code":"out","label":"借出"}]}],
 "links":[{"name":"读者借阅图书","sourceName":"图书读者","targetName":"馆藏图书","cardinality":"1:N"}]
}`

func newSchemaAssistantFixture(t *testing.T) (*modelclient.Config, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-CSRF-Token") != "" || r.Header.Get("Authorization") != "" {
			t.Error("schema provider received private headers")
		}
		content := `{"name":"借阅申请","properties":[{"name":"书名","dataType":"string","required":true}]}`
		var body struct {
			Messages []struct{ Role, Content string }
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Messages) != 2 || body.Messages[1].Role != "user" {
			t.Error("unexpected modeling context")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if body.Messages[1].Content == bundlePrompt {
			content = bundleFixture
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"finish_reason": "stop", "message": map[string]string{"content": content},
		}}})
	}))
	t.Cleanup(provider.Close)
	return &modelclient.Config{Provider: modelclient.OpenAICompatible, BaseURL: provider.URL, Model: "schema-fixture"}, &calls
}

func verifyBundleSuggestions(t *testing.T, editor, visitor *publicSecurityHTTP, base string, calls *atomic.Int32, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	var capabilities struct{ SchemaBundleSuggestions bool }
	editor.request("GET", base+"/metadata/capabilities", nil, nil, 200, &capabilities)
	if !capabilities.SchemaBundleSuggestions {
		t.Fatal("bundle support not advertised")
	}
	path := base + "/metadata/schema-suggestions"
	input := map[string]string{"prompt": bundlePrompt, "scope": "bundle"}
	before := calls.Load()
	visitor.request("POST", path, input, nil, 403, nil)
	editor.request("POST", path, input, map[string]string{"X-CSRF-Token": "invalid"}, 403, nil)
	if calls.Load() != before {
		t.Fatal("denied bundle requests reached provider")
	}
	var preview struct {
		Enums []struct {
			Name  string
			Items []c.EnumValue
		}
		Schemas []struct {
			Name       string
			Properties []struct {
				Name, DataType, EnumName string
				Required                 bool
			}
		}
		Links []struct{ Name, SourceName, TargetName, Cardinality string }
	}
	editor.request("POST", path, input, nil, 200, &preview)
	if calls.Load() != before+1 || len(preview.Enums) != 1 || len(preview.Schemas) != 2 || len(preview.Links) != 1 {
		t.Fatal("unexpected bundle")
	}
	// The suite runs before other definitions are created. Both directories must
	// remain empty until the editor explicitly publishes each proposal.
	for _, suffix := range []string{"", "?view=draft"} {
		var directory struct{ Data []c.CurrentDefinition }
		editor.request("GET", base+"/metadata/definitions"+suffix, nil, nil, 200, &directory)
		if len(directory.Data) != 0 {
			t.Fatal("bundle preview wrote definitions")
		}
	}
	enum := preview.Enums[0]
	status := publish(c.Definition{Kind: c.KindEnum, Name: enum.Name, Enum: &c.Enum{Values: enum.Items}})
	ids := map[string]string{}
	for _, entity := range preview.Schemas {
		if len(entity.Properties) != 1 {
			t.Fatal("unexpected suggested property count")
		}
		p := entity.Properties[0]
		field := c.Property{Name: p.Name, DataType: p.DataType, Required: p.Required}
		if p.EnumName != "" {
			if p.EnumName != enum.Name {
				t.Fatal("unknown enum reference")
			}
			field.EnumID = status.Definition.ID
		}
		current := publish(c.Definition{Kind: c.KindSchema, Name: entity.Name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{field}}})
		ids[entity.Name] = current.Definition.ID
		if entity.Name == "馆藏图书" && current.Definition.Schema.Properties[0].EnumID != status.Definition.ID {
			t.Fatal("enum binding lost")
		}
	}
	link := preview.Links[0]
	current := publish(c.Definition{Kind: c.KindLink, Name: link.Name, Link: &c.Link{
		SourceSchemaID: ids[link.SourceName], TargetSchemaID: ids[link.TargetName], ForwardName: link.Name, ReverseName: "被读者借阅", Cardinality: link.Cardinality, OnDelete: "restrict",
	}})
	edge := current.Definition.Link
	if edge.SourceSchemaID != ids["图书读者"] || edge.TargetSchemaID != ids["馆藏图书"] || edge.Cardinality != "1:N" {
		t.Fatal("published link did not use the selected schema IDs")
	}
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
