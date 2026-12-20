package data

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestCreateTimingsStages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &createTimings{started: time.Now(), attempts: 2, replayed: true}
		time.Sleep(2 * time.Microsecond)
		m.admitted = time.Now()
		time.Sleep(3 * time.Microsecond)
		m.entered = time.Now()
		for _, stage := range []createStage{createGateSQL, createRollbackTail, createGateSQL, createGateMetadata, createCommitTail} {
			end := m.stage(stage)
			time.Sleep(5 * time.Microsecond)
			end()
		}
		var out bytes.Buffer
		m.report(log.New(&out, "", 0), 200, time.Now())
		const want = "data.create_timing status=200 replayed=true attempts=2 total_us=30 queue_us=2 slot_us=28 session_us=3" +
			" metadata_us=0 authorize_us=0 tx_begin_us=0 gate_sql_us=10 gate_metadata_us=5 claim_us=0 receipt_read_us=0" +
			" lookup_us=0 build_us=0 insert_us=0 history_us=0 mentions_us=0 event_us=0 receipt_save_us=0" +
			" reauthorize_us=0 enum_recheck_us=0 commit_tail_us=5 rollback_tail_us=5 event_sql_us=0 commit_call_us=0\n"
		if out.String() != want {
			t.Fatal("create timing fields, units or retry totals changed")
		}
	})
}

func TestCreateTimingsSubmicrosecondCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		m := &createTimings{started: now, admitted: now, entered: now}
		for _, pair := range [][2]createStage{{createEvent, createEventSQL}, {createCommitTail, createCommitCall}} {
			outer, inner := m.stage(pair[0]), m.stage(pair[1])
			time.Sleep(900 * time.Nanosecond)
			inner()
			outer()
			if m.stages[pair[1]] != 900*time.Nanosecond || m.stages[pair[0]] != m.stages[pair[1]] {
				t.Fatal("nested timing lost before reporting")
			}
		}
		var out bytes.Buffer
		m.report(log.New(&out, "", 0), 200, time.Now())
		if !strings.HasSuffix(out.String(), " event_sql_us=0 commit_call_us=0\n") {
			t.Fatal("integer microsecond output must not round up short calls")
		}
	})
}

func TestCreateTimingsScope(t *testing.T) {
	const path = "/data/schemas/private-schema/instances"
	var out bytes.Buffer
	logger := log.New(&out, "", 0)
	for _, tc := range []struct {
		method, url string
		logger      *log.Logger
		timed       bool
	}{
		{"POST", path, nil, false},
		{"GET", path, logger, false},
		{"POST", path + "/bulk-create", logger, false},
		{"POST", path + "/upsert", logger, false},
		{"POST", "/data/schemas/a/b/instances", logger, false},
		{"POST", path, logger, true},
	} {
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m := createTiming(r.Context())
			if (m != nil) != tc.timed || m != nil && m.admitted.IsZero() {
				t.Fatal("unexpected timing context or missing admission")
			}
			m.stage(createMetadata)()
			// A matching path alone cannot establish a managed target.
			w.WriteHeader(http.StatusUnauthorized)
		})
		w := httptest.NewRecorder()
		ProtectResourcesWithCreateTimings(next, tc.logger).ServeHTTP(w, httptest.NewRequest(tc.method, tc.url, nil))
		if w.Code != http.StatusUnauthorized || out.Len() != 0 {
			t.Fatal("unconfirmed or unrelated request produced diagnostics or changed response")
		}
	}
}

type createTimingMetadata []byte

func (body createTimingMetadata) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

type createTimingSink struct {
	bytes.Buffer
	heldSlot bool
}

func (s *createTimingSink) Write(p []byte) (int, error) {
	s.heldSlot = s.heldSlot || len(dataServiceLimiter.slots) != 0
	return s.Buffer.Write(p)
}

func TestCreateTimingsManagedDenial(t *testing.T) {
	d := testDefinition()
	current := c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"}
	var out createTimingSink
	denials := 0
	app := NewHandler(Config{
		MetadataURL: "http://metadata.invalid",
		HTTPClient:  &http.Client{Transport: createTimingMetadata(mustMutationJSON(t, current))},
		Authorizer: authorizerFunc(func(_ context.Context, _ c.Principal, a c.AuthorizationRequest) (c.Decision, error) {
			if a.Operation != "instance.create" || len(dataServiceLimiter.slots) != 1 {
				t.Fatal("wrong permission or lost limiter ownership")
			}
			denials++
			return c.Decision{}, nil
		}),
	})
	f := &mutationFixture{t: t, current: current, p: c.Principal{TenantID: d.TenantID, Subject: "private-user"},
		handler: ProtectResourcesWithCreateTimings(app, log.New(&out, "", 0))}
	f.call("POST", "/instances", c.WriteRequest{IdempotencyKey: "private-key", Values: mutationValues("private-value")}, "", 403)
	line := out.String()
	if denials != 1 || out.heldSlot || strings.Count(line, "\n") != 1 ||
		!strings.HasPrefix(line, "data.create_timing status=403 replayed=false attempts=0 ") ||
		!strings.HasSuffix(line, " commit_tail_us=0 rollback_tail_us=0 event_sql_us=0 commit_call_us=0\n") {
		t.Fatal("denied create should emit one diagnostic after releasing admission")
	}
	for _, private := range []string{"private", d.ID, d.TenantID, d.Name, current.ETag, testFieldCode, "forbidden"} {
		if strings.Contains(line, private) {
			t.Fatal("create diagnostic exposed request, definition or error data")
		}
	}
}

func TestMySQLCreateTimingsReplayAndConflict(t *testing.T) {
	f := newMutationFixture(t)
	var out bytes.Buffer
	f.handler = ProtectResourcesWithCreateTimings(f.handler, log.New(&out, "", 0))
	body := c.WriteRequest{IdempotencyKey: "private-key", Values: mutationValues("private-value")}
	f.call("POST", "/instances", body, "", 201)
	f.call("POST", "/instances", body, "", 200)
	body.Values = mutationValues("different-private-value")
	f.call("POST", "/instances", body, "", 409)
	checkCreateEffects(t, f, 1)
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 3 || strings.Contains(out.String(), "private") || strings.Contains(out.String(), f.current.Definition.ID) {
		t.Fatal("expected only three sanitized timing records")
	}
	for i, fields := range []string{"status=201 replayed=false", "status=200 replayed=true", "status=409 replayed=false"} {
		if !strings.HasPrefix(lines[i], "data.create_timing "+fields+" attempts=1 ") {
			t.Fatal("timing result disagrees with single create response")
		}
		elapsed := func(name string) int64 {
			t.Helper()
			for _, field := range strings.Fields(lines[i]) {
				if raw, ok := strings.CutPrefix(field, name+"="); ok {
					if us, err := strconv.ParseInt(raw, 10, 64); err == nil && us >= 0 {
						return us
					}
				}
			}
			t.Fatalf("missing or invalid %s", name)
			return 0
		}
		// A real round trip can start and end on the same clock tick. Verify
		// containment and absent calls without imposing a latency floor.
		event, commit := elapsed("event_sql_us"), elapsed("commit_call_us")
		if event > elapsed("event_us") || commit > elapsed("commit_tail_us") ||
			i > 0 && event != 0 || i == 2 && commit != 0 {
			t.Fatalf("unexpected request %d timings (us): event=%d sql=%d tail=%d commit=%d", i, elapsed("event_us"), event, elapsed("commit_tail_us"), commit)
		}
		if i > 0 && !strings.Contains(lines[i], " insert_us=0 history_us=0 mentions_us=0 event_us=0 receipt_save_us=0 ") {
			t.Fatal("unexpected write stages on replay or conflict")
		}
	}
}
