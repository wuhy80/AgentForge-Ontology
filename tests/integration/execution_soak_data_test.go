package integration_test

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// The soak routes real worker transactions through a loopback Data listener.
// Keep only aggregate status classes and time, never headers, bodies or IDs.
type soakDataProbe struct {
	mu                           sync.Mutex
	requests, ok, limited, other int
	active, peak                 int
	longest                      time.Duration
}

type soakDataResponse struct {
	http.ResponseWriter
	status int
}

func (w *soakDataResponse) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *soakDataResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (p *soakDataProbe) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/execution/transactions" {
			next.ServeHTTP(w, r)
			return
		}
		p.mu.Lock()
		p.requests++
		p.active++
		p.peak = max(p.peak, p.active)
		p.mu.Unlock()
		start := time.Now()
		resp := &soakDataResponse{ResponseWriter: w}
		defer func() {
			elapsed := time.Since(start)
			p.mu.Lock()
			defer p.mu.Unlock()
			p.active--
			p.longest = max(p.longest, elapsed)
			switch resp.status {
			case http.StatusOK:
				p.ok++
			case http.StatusTooManyRequests:
				p.limited++
			default:
				p.other++
			}
		}()
		next.ServeHTTP(resp, r)
	})
}

func (p *soakDataProbe) report(t *testing.T) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t.Logf("soak_data_http scope=including_warmup requests=%d ok=%d limited=%d other=%d active=%d peak=%d longest_ms=%d", p.requests, p.ok, p.limited, p.other, p.active, p.peak, p.longest.Milliseconds())
}

func TestExecutionSoakDataProbe(t *testing.T) {
	var p soakDataProbe
	entered, release := make(chan struct{}), make(chan struct{})
	handler := p.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("case") {
		case "hold":
			close(entered)
			<-release
			_, _ = w.Write([]byte("ok"))
		case "reject":
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(429)
			_, _ = w.Write([]byte("busy"))
		default:
			w.WriteHeader(503)
		}
	}))
	call := func(kind, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, nil)
		r.Header.Set("case", kind)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	const path = "/internal/execution/transactions"
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- call("hold", path) }()
	<-entered
	rejection := call("reject", path)
	close(release)
	accepted := <-done
	call("other", path)
	call("reject", "/data/transactions")
	if rejection.Code != 429 || rejection.Header().Get("Retry-After") != "1" || rejection.Body.String() != "busy" || accepted.Code != 200 || accepted.Body.String() != "ok" {
		t.Fatal("probe changed Data response")
	}
	if p.requests != 3 || p.ok != 1 || p.limited != 1 || p.other != 1 || p.active != 0 || p.peak != 2 {
		t.Fatal("probe miscounted transaction requests")
	}
}
