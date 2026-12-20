package integration_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync"
	"testing"
	"time"
)

// Transport callbacks can race with response processing and with each
// other. Only attribute phases to a single, fully observed send.
type soakPostClock struct {
	start             time.Time
	mu                sync.Mutex
	got, wrote, first time.Time
	reused, ambiguous bool
}

func newSoakPostTrace(start time.Time) *soakPostClock { return &soakPostClock{start: start} }

func (c *soakPostClock) context(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			at := time.Now()
			c.mu.Lock()
			defer c.mu.Unlock()
			if !c.got.IsZero() {
				c.ambiguous = true
			}
			c.got, c.reused = at, info.Reused
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			at := time.Now()
			c.mu.Lock()
			defer c.mu.Unlock()
			if !c.wrote.IsZero() || info.Err != nil {
				c.ambiguous = true
			}
			c.wrote = at
		},
		GotFirstResponseByte: func() {
			at := time.Now()
			c.mu.Lock()
			defer c.mu.Unlock()
			if !c.first.IsZero() {
				c.ambiguous = true
			}
			c.first = at
		},
	})
}

type soakPostTrace struct {
	sequence, status                       int
	elapsed, connection, write, wait, body time.Duration
	valid, reused                          bool
}

func (c *soakPostClock) finish(sequence, status int, elapsed time.Duration) soakPostTrace {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := soakPostTrace{sequence: sequence, status: status, elapsed: elapsed}
	end := c.start.Add(elapsed)
	if c.ambiguous || c.got.Before(c.start) || c.wrote.Before(c.got) || c.first.Before(c.wrote) || end.Before(c.first) {
		return result
	}
	result.valid, result.reused = true, c.reused
	result.connection = c.got.Sub(c.start)
	result.write = c.wrote.Sub(c.got)
	result.wait = c.first.Sub(c.wrote)
	result.body = end.Sub(c.first)
	return result
}

func (p soakPostTrace) String() string {
	prefix := fmt.Sprintf("sequence=%d tenant=%d status=%d total_us=%d", p.sequence, soakTenant(p.sequence), p.status, p.elapsed.Microseconds())
	if !p.valid {
		return prefix + " timing=unavailable"
	}
	return fmt.Sprintf("%s reused=%t connection_us=%d write_us=%d wait_us=%d body_us=%d", prefix, p.reused, p.connection.Microseconds(), p.write.Microseconds(), p.wait.Microseconds(), p.body.Microseconds())
}

// The first POST cannot complete until the second has reached the same
// server through a different connection. No external services are involved.
func TestExecutionSoakSlowHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first := make(chan struct{})
	second := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Idempotency-Key") {
		case "first":
			close(first)
			select {
			case <-ctx.Done():
				return
			case <-second:
			}
		case "second":
			close(second)
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"queued"}`))
	}))
	defer server.Close()
	client := executionHTTP{client: server.Client()}
	post := func(key string) (soakPostTrace, error) {
		began := time.Now()
		trace := newSoakPostTrace(began)
		var response struct{ Status string }
		_, status, err := client.doRequest(trace.context(ctx), "POST", server.URL, struct{}{}, map[string]string{"Idempotency-Key": key}, &response, http.StatusAccepted)
		if err != nil {
			return soakPostTrace{}, err
		}
		if response.Status != "queued" {
			return soakPostTrace{}, fmt.Errorf("unexpected admission status")
		}
		return trace.finish(1, status, time.Since(began)), nil
	}
	done := make(chan soakPostTrace, 1)
	go func() {
		slow, err := post("first")
		if err != nil {
			cancel()
		}
		done <- slow
	}()
	select {
	case <-ctx.Done():
		<-done
		t.Fatal("no first request")
	case <-first:
	}
	// Receiving second before releasing first proves overlap even on
	// platforms where adjacent timer readings can be identical.
	fast, err := post("second")
	if err != nil {
		cancel()
	}
	slow := <-done
	if err != nil || !slow.valid || !fast.valid || slow.wait < 0 || fast.reused {
		t.Fatalf("invalid concurrent timing: %v %v %v", slow, fast, err)
	}
}

func TestExecutionSoakPostTrace(t *testing.T) {
	origin := time.Now()
	ms := time.Millisecond
	c := newSoakPostTrace(origin)
	c.got, c.wrote, c.first = origin.Add(ms), origin.Add(3*ms), origin.Add(305*ms)
	got := c.finish(10, 202, 306*ms)
	if !got.valid || got.connection != ms || got.write != 2*ms || got.wait != 302*ms || got.body != ms {
		t.Fatal(got)
	}
	if c.finish(1, 202, 200*ms).valid {
		t.Fatal("first byte arrived after completion")
	}
	c.first = time.Time{}
	if c.finish(1, 202, 400*ms).valid {
		t.Fatal("missing first byte")
	}
	tr := httptrace.ContextClientTrace(c.context(t.Context()))
	tr.GotConn(httptrace.GotConnInfo{})
	tr.WroteRequest(httptrace.WroteRequestInfo{})
	tr.GotFirstResponseByte()
	if c.finish(1, 202, time.Since(origin)).valid {
		t.Fatal("ambiguous retry")
	}
}
