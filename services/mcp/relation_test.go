package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type relationTransport func(*http.Request) (*http.Response, error)

func (f relationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestQueryToolRelationForwarding(t *testing.T) {
	session := c.Session{User: c.User{ID: "user", TenantID: "tenant", Enabled: true}, ExpiresAt: time.Now().Add(time.Hour).Unix(),
		AccessScopes: []string{ScopeDiscover, ScopeQuery}, AccessTokenID: "fixture"}
	identity := requestIdentity{session: session, token: "mcp_" + strings.Repeat("0", 64)}
	ctx := context.WithValue(context.Background(), identityKey{}, identity)
	for _, tc := range []struct {
		operator, direction string
		limit, status       int
		want                string
	}{
		{"exists", "out", 100, 200, `"9007199254740993"`},
		{"not_exists", "in", 1, 200, `"9007199254740993"`},
		{"not_exists", "out", 1, 403, `"status":403`},
		{"exists", "in", 101, 0, `"code":"invalid_arguments"`},
	} {
		t.Run(tc.operator+"_"+tc.direction, func(t *testing.T) {
			q := c.QuerySpec{From: c.Source{SchemaID: "notes"}, Select: []string{"count"}, Page: c.Page{Limit: tc.limit},
				Relation: &c.RelationFilter{LinkID: "link", Direction: tc.direction, Operator: tc.operator,
					Where: &c.Expression{Op: "eq", Field: "amount", Value: json.RawMessage(`"123456789012345678.901"`)}}}
			args, err := json.Marshal(map[string]any{"query": q})
			if err != nil {
				t.Fatal(err)
			}
			checker := &fakeChecker{session: session}
			g := gateway{cfg: Config{DataURL: "https://data.invalid", SessionChecker: checker}}
			g.client = &http.Client{Transport: relationTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var got c.QuerySpec
				if tc.status == 0 || r.Method != "POST" || r.URL.Path != "/data/query" || r.Header.Get("Authorization") != "Bearer "+identity.token ||
					json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got, q) {
					t.Fatal("unexpected upstream call or changed relation query")
				}
				body := `{"data":[{"id":"note","values":{"count":"9007199254740993"}}],"hasMore":false}`
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			result, err := g.queryTool(ctx, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Arguments: args}})
			if err != nil || result == nil || result.IsError != (tc.status != 200) {
				t.Fatal("unexpected relation result or error")
			}
			structured, err := json.Marshal(result.StructuredContent)
			if err != nil || !strings.Contains(string(structured), tc.want) {
				t.Fatal("unexpected structured relation response")
			}
			if tc.status == 200 && len(checker.checks) != 1 {
				t.Fatal("successful results require a fresh identity check")
			}
		})
	}
}
