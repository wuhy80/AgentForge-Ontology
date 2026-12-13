package integration_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/services/metadata/helpdocs"
)

type helpInferenceFixture struct {
	service          *helpdocs.Service
	started, release chan struct{}
	hold             atomic.Bool
	calls            atomic.Int32
	once             sync.Once
}

func (f *helpInferenceFixture) resume() { f.once.Do(func() { close(f.release) }) }
func newHelpInferenceFixture(t *testing.T) *helpInferenceFixture {
	t.Helper()
	f := &helpInferenceFixture{started: make(chan struct{}), release: make(chan struct{})}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-CSRF-Token") != "" {
			t.Error("help provider received private session headers")
		}
		var input struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil || len(input.Messages) != 2 {
			http.Error(w, "invalid fixture request", 400)
			return
		}
		var context struct {
			Question string            `json:"question"`
			Sources  []helpdocs.Source `json:"sources"`
		}
		if json.Unmarshal([]byte(input.Messages[1].Content), &context) != nil || len(context.Sources) == 0 {
			http.Error(w, "invalid fixture context", 400)
			return
		}
		if f.hold.CompareAndSwap(true, false) {
			close(f.started)
			select {
			case <-f.release:
			case <-r.Context().Done():
				return
			}
		}
		quote := []rune(context.Sources[0].Text)
		if len(quote) > 80 {
			quote = quote[:80]
		}
		content, _ := json.Marshal(map[string]any{"insufficient": false, "passages": []helpdocs.Passage{{SourceID: context.Sources[0].ID, Quote: string(quote)}}})
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(content)}}}})
	}))
	t.Cleanup(server.Close)
	t.Cleanup(f.resume)
	var err error
	f.service, err = helpdocs.New(helpdocs.Config{Endpoint: server.URL, Model: "public-help-protocol-fixture"})
	if err != nil {
		t.Fatal("prepare help fixture")
	}
	return f
}

func verifyHelpAssistant(t *testing.T, browser *publicSecurityHTTP, meta string, f *helpInferenceFixture) {
	t.Helper()
	var status helpdocs.Status
	browser.request("GET", meta+"/metadata/help", nil, nil, 200, &status)
	if !status.AIAvailable || status.Revision == "" {
		t.Fatal("help availability missing")
	}
	input := map[string]string{"question": "如何恢复删除记录", "revision": status.Revision}
	before := f.calls.Load()
	browser.request("POST", meta+"/metadata/help/ask", input, map[string]string{"X-CSRF-Token": "invalid"}, 403, nil)
	if f.calls.Load() != before {
		t.Fatal("CSRF failure reached model")
	}
	var answer helpdocs.Answer
	browser.request("POST", meta+"/metadata/help/ask", input, nil, 200, &answer)
	if answer.Status != "answered" || len(answer.Sources) == 0 || len(answer.Passages) == 0 {
		t.Fatal("help did not provide cited passages")
	}
	browser.request("POST", meta+"/metadata/help/ask", map[string]string{"question": "恢复记录", "revision": "old"}, nil, 409, nil)
	// Revoke this independent real cookie session while inference is pending.
	f.hold.Store(true)
	raw, _ := json.Marshal(input)
	req := browser.newRequest("POST", meta+"/metadata/help/ask", bytes.NewReader(raw), nil)
	finished := make(chan int, 1)
	go func() {
		response, err := browser.client.Do(req)
		if err != nil {
			finished <- 0
			return
		}
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, response.Body)
		finished <- response.StatusCode
	}()
	select {
	case <-f.started:
	case <-time.After(8 * time.Second):
		t.Fatal("help inference not started")
	}
	browser.request("POST", meta+"/metadata/auth/logout", nil, nil, 204, nil)
	f.resume()
	select {
	case code := <-finished:
		if code != 401 {
			t.Fatal("revoked session received pending answer", code)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("revoked answer did not finish")
	}
}
