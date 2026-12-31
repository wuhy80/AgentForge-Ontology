package metadata

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform/modelclient"
)

const suggestionSample = `{"name":"图书","properties":[{"name":"书名","dataType":"string","required":false}]}`

func TestParseSchemaSuggestion(t *testing.T) {
	for _, kind := range []string{"string", "text", "int64", "decimal", "boolean", "timestamp"} {
		out, err := parseSchemaSuggestion(strings.Replace(suggestionSample, "string", kind, 1))
		if err != nil || out.Properties[0].DataType != kind || *out.Properties[0].Required {
			t.Fatalf("invalid %s preview: %v", kind, err)
		}
	}
	field := `{"name":"Title","dataType":"string","required":true}`
	for _, raw := range []string{
		strings.Replace(suggestionSample, "false", `false,"enumName":"状态"`, 1),
		strings.Replace(suggestionSample, "false", `false,"enumName":null`, 1),
		"", suggestionSample + "{}", strings.Repeat(" ", 32<<10) + suggestionSample,
		strings.Replace(suggestionSample, `"图书"`, `"   "`, 1),
		strings.Replace(suggestionSample, "string", "file", 1),
		strings.Replace(suggestionSample, "false", "null", 1),
		strings.Replace(suggestionSample, `,"required":false`, "", 1),
		strings.Replace(suggestionSample, "false", `true,"mapping":{}`, 1),
		strings.Replace(suggestionSample, "false", `true,"id":"fake"`, 1),
		`{"name":"书","properties":[]}`,
		`{"name":"书","properties":[` + field + "," + strings.Replace(field, "Title", " title ", 1) + "]}",
		`{"name":"书","properties":[` + strings.Repeat(field+",", 20) + field + "]}",
	} {
		if _, err := parseSchemaSuggestion(raw); err == nil {
			t.Fatal("accepted invalid model output")
		}
	}
}

const bundleSample = `{"schemas":[{"name":"图书","properties":[{"name":"状态","dataType":"string","required":true,"enumName":"图书状态"}]}],"enums":[{"name":"图书状态","items":[{"code":"new","label":"新书"}]}],"links":[{"name":"关联","sourceName":"图书","targetName":"图书","cardinality":"1:N"}]}`

func TestParseSchemaBundle(t *testing.T) {
	for _, cardinality := range []string{"1:1", "N:1", "1:N", "N:M"} {
		raw := strings.NewReplacer("1:N", cardinality, `"sourceName":"图书"`, `"sourceName":" 图书 "`, `"enumName":"图书状态"`, `"enumName":" 图书状态 "`).Replace(bundleSample)
		result, err := parseSchemaBundle(raw)
		if err != nil || result.Schemas[0].Properties[0].EnumName != "图书状态" || result.Links[0].SourceName != "图书" || result.Links[0].Cardinality != cardinality {
			t.Fatalf("failed to resolve %s preview: %v", cardinality, err)
		}
	}
	if _, err := parseSchemaBundle(`{"schemas":[` + suggestionSample + `],"enums":[],"links":[]}`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range [][2]string{
		{`"name":"关联"`, `"name":" 图书 "`},
		{`"name":"关联"`, `"name":"` + strings.Repeat("联", 125) + `"`},
		{`"name":"图书状态"`, `"name":"图书"`},
		{`"sourceName":"图书"`, `"sourceName":"其他对象"`},
		{`"targetName":"图书"`, `"targetName":"图书状态"`},
		{`"enumName":"图书状态"`, `"enumName":"图书"`},
		{`"enumName":"图书状态"`, `"enumName":null`},
		{"string", "int64"}, {"1:N", "N:N"},
		{`"code":"new"`, `"code":" bad "`},
		{`"code":"new"`, `"code":"` + strings.Repeat("图", 43) + `"`},
		{`"code":"new"`, `"code":"new","id":"fake"`},
		{`"label":"新书"`, `"label":"新书"},{"code":"new","label":"其它"`},
		{`"label":"新书"`, `"label":"新书"},{"code":"other","label":" 新书 "`},
		{`"schemas":[`, `"schemas":[` + strings.Repeat(suggestionSample+",", 6)},
		{`"links":`, `"unexpected":`},
	} {
		raw := strings.Replace(bundleSample, tc[0], tc[1], 1)
		if _, err := parseSchemaBundle(raw); err == nil {
			t.Fatalf("accepted invalid replacement %q", tc[1])
		}
	}
	for _, raw := range []string{suggestionSample, bundleSample + "{}", `{"schemas":[` + suggestionSample + `],"enums":null,"links":[]}`, `{"schemas":[],"enums":[],"links":[]}`} {
		if _, err := parseSchemaBundle(raw); err == nil {
			t.Fatal("accepted invalid bundle shape")
		}
	}
}

func TestSchemaSuggestionHTTP(t *testing.T) {
	const prompt = `{"prompt":"  管理图书  "}`
	const bundlePrompt = `{"prompt":"管理图书","scope":"bundle"}`
	for _, tc := range []struct {
		name, body            string
		status, expectedCalls int32
	}{
		{"unsupported_scope", `{"prompt":"管理图书","scope":"apply"}`, 422, 0},
		{"null_scope", `{"prompt":"管理图书","scope":null}`, 422, 0},
		{"bundle", bundlePrompt, 200, 1},
		{"wrong_shape", bundlePrompt, 502, 1},
		{"enum_forbidden", bundlePrompt, 403, 0},
		{"link_revoked", bundlePrompt, 403, 1},
		{"ok", prompt, 200, 1}, {"missing_config", prompt, 503, 0}, {"forbidden", prompt, 403, 0}, {"permission_revoked", prompt, 403, 1}, {"session_changed", prompt, 401, 1}, {"without_cookie", prompt, 401, 0}, {"unknown_input", `{"prompt":"图书","tenantId":"other"}`, 400, 0}, {"empty", `{"prompt":"  "}`, 422, 0}, {"oversized", `{"prompt":"` + strings.Repeat("中", 1001) + `"}`, 422, 0}, {"truncated", prompt, 502, 1}, {"bad_content", prompt, 502, 1}, {"upstream_error", prompt, 503, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				raw, _ := io.ReadAll(r.Body)
				var req struct {
					Model    string
					Messages []struct{ Role, Content string }
				}
				if json.Unmarshal(raw, &req) != nil || req.Model != "model" || len(req.Messages) != 2 || req.Messages[1].Role != "user" || req.Messages[1].Content != "管理图书" || r.URL.Path != "/chat/completions" {
					t.Error("invalid model request")
				}
				if r.Header.Get("Cookie") != "" || r.Header.Get("X-CSRF-Token") != "" || r.Header.Get("Authorization") != "Bearer test-provider-key" || strings.Contains(string(raw), "private-") {
					t.Error("unexpected identity or credential forwarding")
				}
				content, finish := suggestionSample, "stop"
				if tc.body == bundlePrompt && tc.name != "wrong_shape" {
					content = bundleSample
				}
				switch tc.name {
				case "upstream_error":
					http.Error(w, "private-error", 500)
					return
				case "truncated":
					finish = "length"
				case "bad_content":
					content = `{"private-error":"secret"}`
				}
				json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": finish, "message": map[string]string{"content": content}}}})
			}))
			defer provider.Close()
			p := contracts.Principal{TenantID: "private-tenant", Subject: "private-user"}
			var authKinds []contracts.Kind
			h := &handler{cfg: Config{
				SchemaAI: &modelclient.Config{BaseURL: provider.URL, Model: "model", APIKey: "test-provider-key"},
				SessionChecker: businessSessionCheckerFunc(func(ctx context.Context, check contracts.SessionCheck) (contracts.Session, error) {
					user := contracts.User{ID: p.Subject, TenantID: p.TenantID, Enabled: true, ETag: "same"}
					if tc.name == "session_changed" && calls.Load() > 0 {
						user.ETag = "new"
					}
					return contracts.Session{User: user, ExpiresAt: time.Now().Add(time.Minute).Unix()}, nil
				}),
				Authorizer: authorizerFunc(func(ctx context.Context, principal contracts.Principal, r contracts.AuthorizationRequest) (contracts.Decision, error) {
					authKinds = append(authKinds, r.Kind)
					if (tc.body != bundlePrompt && r.Kind != contracts.KindSchema) || r.ResourceID != "" || r.Operation != "definition.edit" || principal.Subject != p.Subject || principal.TenantID != p.TenantID {
						t.Fatal("incorrect edit authorization")
					}
					denied := tc.name == "forbidden" || (tc.name == "permission_revoked" && calls.Load() > 0) ||
						(tc.name == "enum_forbidden" && r.Kind == contracts.KindEnum) ||
						(tc.name == "link_revoked" && r.Kind == contracts.KindLink && calls.Load() > 0)
					return contracts.Decision{Allow: !denied}, nil
				}),
			}}
			if tc.name == "missing_config" {
				h.cfg.SchemaAI = nil
			}
			r := httptest.NewRequest("POST", "https://example.com/metadata/schema-suggestions", strings.NewReader(tc.body))
			r.Header.Set("Origin", "https://example.com")
			r.Header.Set("X-CSRF-Token", strings.Repeat("a", 64))
			if tc.name != "without_cookie" {
				r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: strings.Repeat("b", 64)})
			}
			w := httptest.NewRecorder()
			h.wrap(h.suggestSchema)(w, r.WithContext(platform.WithPrincipal(r.Context(), p)))
			if int32(w.Code) != tc.status || calls.Load() != tc.expectedCalls || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "private-") || strings.Contains(w.Body.String(), "test-provider-key") {
				t.Fatalf("status %d, model calls %d, body %s", w.Code, calls.Load(), w.Body.String())
			}
			expected := suggestionSample
			if tc.name == "bundle" {
				expected = bundleSample
				if len(authKinds) != 6 {
					t.Fatal("missing initial authorization or recheck")
				}
				for i, k := range authKinds {
					if k != []contracts.Kind{contracts.KindSchema, contracts.KindEnum, contracts.KindLink}[i%3] {
						t.Fatal("unexpected kind authorization")
					}
				}
			}
			if w.Code == 200 && strings.TrimSpace(w.Body.String()) != expected {
				t.Fatal("response differs from suggestion")
			}
			if w.Code != 200 && strings.Contains(w.Body.String(), "图书") {
				t.Fatal("returned suggestion after failure")
			}
		})
	}
}
