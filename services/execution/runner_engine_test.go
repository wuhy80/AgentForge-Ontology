package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

const (
	engineTestImage   = "registry.example:5000/team/python:3.12-alpine"
	engineTestID      = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	engineTestUUID    = "7b0191bf-7938-4d31-a138-82142e8ae350"
	engineTestName    = "ontology-python-" + engineTestUUID
	engineTestPrivate = "private-daemon-detail"
)

type engineTestTransport func(*http.Request) (*http.Response, error)

func (f engineTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type engineTestQuery struct {
	path, key, value string
}

var (
	engineImageQuery   = engineTestQuery{path: "/v1.44/images/" + engineTestImage + "/json"}
	engineRuntimeQuery = engineTestQuery{"/v1.44/containers/json", "label", "ontology.execution.runtime"}
	engineAbsentQuery  = engineTestQuery{"/v1.44/containers/json", "name", "^/" + engineTestName + "$"}
)

func (q engineTestQuery) engine(t *testing.T, reply engineTestTransport) *localDockerEngine {
	t.Helper()
	calls := 0
	t.Cleanup(func() {
		if calls != 1 {
			t.Errorf("got %d Engine requests, want one", calls)
		}
	})
	transport := engineTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodGet || r.URL.Path != q.path || r.URL.Fragment != "" {
			t.Errorf("unexpected Engine request: %s %s", r.Method, r.URL)
		}
		if (r.Body != nil && r.Body != http.NoBody) || r.ContentLength != 0 {
			t.Error("Engine query must not send a body")
		}
		if q.key == "" {
			if r.URL.RawQuery != "" {
				t.Errorf("unexpected image query: %s", r.URL.RawQuery)
			}
		} else {
			params, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil || len(params) != 2 || len(params["all"]) != 1 || params.Get("all") != "1" || len(params["filters"]) != 1 {
				t.Errorf("expected all=1 and one filters parameter, got %s", r.URL.RawQuery)
			}
			// Docker accepts both a list of values and a set encoded as a boolean map.
			var filters any
			if err := json.Unmarshal([]byte(params.Get("filters")), &filters); err != nil ||
				(!reflect.DeepEqual(filters, map[string]any{q.key: []any{q.value}}) &&
					!reflect.DeepEqual(filters, map[string]any{q.key: map[string]any{q.value: true}})) {
				t.Errorf("expected only %s=%s, got %s", q.key, q.value, params.Get("filters"))
			}
		}
		return reply(r)
	})
	return &localDockerEngine{client: &http.Client{Transport: transport}}
}

func (q engineTestQuery) response(t *testing.T, status int, body string) *localDockerEngine {
	t.Helper()
	return q.engine(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    status,
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: -1,
		}, nil
	})
}

func TestLocalDockerEngineImageID(t *testing.T) {
	inspect := func(id, os string) string {
		return fmt.Sprintf(`{"Id":%q,"Os":%q,"Architecture":"amd64"}`, id, os)
	}
	valid := inspect(engineTestID, "linux")
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"linux", 200, valid, engineTestID},
		{"not found", 404, valid, ""},
		{"non linux", 200, inspect(engineTestID, "windows"), ""},
		{"missing os", 200, `{"Id":"` + engineTestID + `"}`, ""},
		{"missing id", 200, `{"Os":"linux"}`, ""},
		{"wrong algorithm", 200, inspect("sha512"+engineTestID[6:], "linux"), ""},
		{"short", 200, inspect(engineTestID[:len(engineTestID)-1], "linux"), ""},
		{"long", 200, inspect(engineTestID+"0", "linux"), ""},
		{"uppercase", 200, inspect(strings.Replace(engineTestID, "f", "F", 1), "linux"), ""},
		{"non hex", 200, inspect(strings.Replace(engineTestID, "f", "g", 1), "linux"), ""},
		{"truncated", 200, valid[:len(valid)-1], ""},
		{"trailing json", 200, valid + "{}", ""},
		// A truncated read would still yield valid JSON, so check the byte limit itself.
		{"oversized", 200, valid + strings.Repeat(" ", (2<<20)+1-len(valid)), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := engineImageQuery.response(t, tc.status, tc.body)
			got, err := e.imageID(t.Context(), engineTestImage)
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("imageID = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestLocalDockerEngineRejectsInvalidNamesBeforeRequest(t *testing.T) {
	transport := engineTestTransport(func(r *http.Request) (*http.Response, error) {
		t.Errorf("invalid name reached transport: %s", r.URL)
		return nil, errors.New("unexpected request")
	})
	e := &localDockerEngine{client: &http.Client{Transport: transport}}
	for _, image := range []string{"../containers", "repo/../../containers", "repo/%2e%2e/containers", "python?all=1", "python#fragment", `repo\..\containers`} {
		if id, err := e.imageID(t.Context(), image); err == nil || id != "" {
			t.Errorf("imageID(%q) = %q, %v", image, id, err)
		}
	}
	for _, name := range []string{"ontology-python-.*", engineTestName + "$|^/other", "unrelated"} {
		if absent, err := e.absent(t.Context(), name); err == nil || absent {
			t.Errorf("absent(%q) = %v, %v", name, absent, err)
		}
	}
}

func TestLocalDockerEngineRuntimeContainers(t *testing.T) {
	const js = "ontology-javascript-" + engineTestUUID
	const goName = "ontology-go-" + engineTestUUID
	const other = "ontology-python-61fa0fb7-ad29-43e0-b884-126024b18986"
	body := `[
		{"Names":["/` + engineTestName + `"],"Labels":{"ontology.execution.runtime":"python","ontology.execution.deadline":"1700000000"}},
		{"Names":["/` + js + `"],"Labels":{"ontology.execution.runtime":"javascript","ontology.execution.deadline":"4102444800"}},
		{"Names":["/` + goName + `"],"Labels":{"ontology.execution.runtime":"go","ontology.execution.deadline":"1800000000"}},
		{"Names":["/` + other + `"],"Labels":{"ontology.execution.runtime":"go","ontology.execution.deadline":"1"}},
		{"Names":["/` + other + `"],"Labels":{"ontology.execution.deadline":"2"}},
		{"Names":["/ontology-python-not-a-uuid"],"Labels":{"ontology.execution.runtime":"python","ontology.execution.deadline":"3"}},
		{"Names":["/` + other + `-extra"],"Labels":{"ontology.execution.runtime":"python","ontology.execution.deadline":"4"}},
		{"Names":["/ontology-ruby-` + engineTestUUID + `"],"Labels":{"ontology.execution.runtime":"ruby","ontology.execution.deadline":"5"}},
		{"Names":["/unrelated","/` + other + `"],"Labels":{"ontology.execution.runtime":"python","ontology.execution.deadline":"6"}}
	]`
	e := engineRuntimeQuery.response(t, http.StatusOK, body)
	got, err := e.runtimeContainers(t.Context())
	want := map[string]int64{engineTestName: 1700000000, js: 4102444800, goName: 1800000000}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("runtimeContainers = %v, %v, want %v", got, err, want)
	}
}

func TestLocalDockerEngineRejectsIncompleteRecovery(t *testing.T) {
	const first = `{"Names":["/ontology-go-` + engineTestUUID + `"],"Labels":{"ontology.execution.runtime":"go","ontology.execution.deadline":"1700000000"}}`
	const prefix = `{"Names":["/` + engineTestName + `"],"Labels":{"ontology.execution.runtime":"python"`
	for _, tc := range []struct{ name, row string }{
		{"empty names", `{"Names":[]}`},
		{"missing deadline", prefix + `}}`},
		{"invalid deadline", prefix + `,"ontology.execution.deadline":"bad"}}`},
		{"zero deadline", prefix + `,"ontology.execution.deadline":"0"}}`},
		{"negative deadline", prefix + `,"ontology.execution.deadline":"-1"}}`},
		{"overflow", prefix + `,"ontology.execution.deadline":"9223372036854775808"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := engineRuntimeQuery.response(t, http.StatusOK, "["+first+","+tc.row+"]")
			if got, err := e.runtimeContainers(t.Context()); err == nil || len(got) != 0 {
				t.Fatalf("incomplete scan returned %v, %v", got, err)
			}
		})
	}
}

func TestLocalDockerEngineContainerBudget(t *testing.T) {
	var rows []string
	for i := 0; i < 257; i++ {
		rows = append(rows, fmt.Sprintf(`{"Names":["/ontology-go-7b0191bf-7938-4d31-a138-%012x"],"Labels":{"ontology.execution.runtime":"go","ontology.execution.deadline":"1700000000"}}`, i))
	}
	for _, n := range []int{0, 256, 257} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			e := engineRuntimeQuery.response(t, http.StatusOK, "["+strings.Join(rows[:n], ",")+"]")
			got, err := e.runtimeContainers(t.Context())
			if n > 256 {
				if err == nil || len(got) != 0 {
					t.Fatalf("over budget: returned %d containers, %v", len(got), err)
				}
			} else if err != nil || len(got) != n {
				t.Fatalf("got %d containers, %v, want %d", len(got), err, n)
			}
		})
	}
}

func TestLocalDockerEngineAbsent(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		body          string
		want, wantErr bool
	}{
		{"empty", 200, " []\n", true, false},
		{"present", 200, `[{"Names":["/` + engineTestName + `"]}]`, false, false},
		{"missing names", 200, `[{}]`, false, false},
		{"null", 200, "null", false, true},
		{"missing", 200, "", false, true},
		{"object", 200, "{}", false, true},
		{"truncated", 200, "[", false, true},
		{"trailing json", 200, "[]null", false, true},
		{"not found", 404, "[]", false, true},
		{"daemon failure", 500, "[]", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := engineAbsentQuery.response(t, tc.status, tc.body)
			got, err := e.absent(t.Context(), engineTestName)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("absent = %v, %v, want %v, error=%v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestLocalDockerEngineQueryFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query engineTestQuery
		call  func(*localDockerEngine, context.Context) (bool, error)
	}{
		{"image", engineImageQuery, func(e *localDockerEngine, ctx context.Context) (bool, error) {
			id, err := e.imageID(ctx, engineTestImage)
			return id != "", err
		}},
		{"containers", engineRuntimeQuery, func(e *localDockerEngine, ctx context.Context) (bool, error) {
			containers, err := e.runtimeContainers(ctx)
			return len(containers) != 0, err
		}},
		{"absent", engineAbsentQuery, func(e *localDockerEngine, ctx context.Context) (bool, error) {
			return e.absent(ctx, engineTestName)
		}},
	} {
		for _, failure := range []string{"cancel", "transport", "daemon"} {
			t.Run(tc.name+"/"+failure, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var e *localDockerEngine
				switch failure {
				case "cancel":
					e = tc.query.engine(t, func(r *http.Request) (*http.Response, error) {
						cancel()
						if !errors.Is(r.Context().Err(), context.Canceled) {
							t.Error("request did not inherit caller cancellation")
						}
						// A successful response can race cancellation. Do not release it.
						body := "[]"
						if tc.query == engineImageQuery {
							body = `{"Id":"` + engineTestID + `","Os":"linux"}`
						}
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
					})
				case "transport":
					e = tc.query.engine(t, func(*http.Request) (*http.Response, error) {
						return nil, errors.New(engineTestPrivate)
					})
				case "daemon":
					e = tc.query.response(t, http.StatusInternalServerError, `{"message":"`+engineTestPrivate+`"}`)
				}
				if result, err := tc.call(e, ctx); result || err == nil || strings.Contains(err.Error(), engineTestPrivate) {
					t.Fatalf("expected no result and a sanitized error, got %v, %v", result, err)
				}
			})
		}
	}
}
