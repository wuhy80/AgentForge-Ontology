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

func TestSchemaSuggestionHTTP(t *testing.T) {
	const prompt = `{"prompt":"  管理图书  "}`
	for _, tc := range []struct {
		name, body            string
		status, expectedCalls int32
	}{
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
					if r.Kind != contracts.KindSchema || r.ResourceID != "" || r.Operation != "definition.edit" || principal.Subject != p.Subject || principal.TenantID != p.TenantID {
						t.Fatal("incorrect edit authorization")
					}
					return contracts.Decision{Allow: tc.name != "forbidden" && !(tc.name == "permission_revoked" && calls.Load() > 0)}, nil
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
			if w.Code == 200 && strings.TrimSpace(w.Body.String()) != suggestionSample {
				t.Fatal("response differs from suggestion")
			}
			if w.Code != 200 && strings.Contains(w.Body.String(), "图书") {
				t.Fatal("returned suggestion after failure")
			}
		})
	}
}
