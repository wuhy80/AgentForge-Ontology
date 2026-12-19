package execution

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestRemoteDataAdmissionBusy(t *testing.T) {
	const busy = `{"code":"data_busy","message":"busy"}`
	for _, tc := range []struct {
		name        string
		status      int
		retry, body string
		admission   bool
	}{
		{"admission", 429, "1", busy, true},
		{"other limit", 429, "1", `{"code":"job_queue_full"}`, false},
		{"unexpected status", 503, "1", busy, false},
		{"missing delay", 429, "", busy, false},
		{"longer delay", 429, "2", busy, false},
		{"unexpected response", 429, "1", `{"code":"data_busy","committed":true}`, false},
		{"trailing data", 429, "1", busy + "{}", false},
		{"oversize", 429, "1", busy + strings.Repeat(" ", 1024), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.retry != "" {
					w.Header().Set("Retry-After", tc.retry)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer s.Close()
			client := RemoteDataTransactions{URL: s.URL, ServiceToken: strings.Repeat("k", 48)}
			_, err := client.Execute(t.Context(), c.ExecutionTransactionRequest{})
			var api *apiError
			if !errors.As(err, &api) || api.status != 503 || api.code != "transaction_pending" || (err == errDataAdmissionBusy) != tc.admission {
				t.Fatal("unexpected admission or public error classification")
			}
		})
	}
}

func TestWorkerDataAdmissionBusy(t *testing.T) {
	for _, scenario := range []string{"success", "revoked", "expired", "canceled", "still_busy", "third_retry", "revoked_late", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				f, store, runner := dataFixture()
				action := f.fn
				action.Kind, action.ID, action.Action, action.Function = c.KindAction, "busy-action", action.Function, nil
				f.meta.set(action)
				expires := time.Now().Add(time.Minute)
				if scenario == "expired" {
					expires = time.Now().Add(500 * time.Millisecond)
				}
				record := Record{TenantID: "tenant", SubjectID: "user", RequestKey: "busy-key", Root: action, Implementation: action,
					Job:        &jobAdmission{SessionFingerprint: "session", ExpiresAt: expires},
					Invocation: c.Invocation{ID: "job", Attempt: 1, Status: "running", CreatedAt: time.Now().UTC().Format(jobTimeLayout)}}
				if ok, err := store.Claim(ctx, record); err != nil || !ok {
					t.Fatal("seed job")
				}
				calls := 0
				var first time.Time
				var intent string
				data := dataClientFunc(func(_ context.Context, request c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
					calls++
					if calls == 1 {
						first = time.Now()
						intent = digest(request)
						if request.Lookup || request.Transaction.IdempotencyKey != "execution:job" {
							t.Fatal("wrong first request")
						}
						switch scenario {
						case "unknown":
							return c.WriteTransactionResult{}, errors.New("unknown")
						case "revoked":
							f.auth.loggedOut.Store(true)
						case "canceled":
							cancel()
						}
						return c.WriteTransactionResult{}, errDataAdmissionBusy
					}
					delay := time.Second << (calls - 2)
					elapsed := time.Since(first)
					first = time.Now()
					if calls > 4 || elapsed < delay || elapsed >= delay+250*time.Millisecond || request.Lookup != (scenario == "expired") {
						t.Fatal("unexpected delay, attempt or lookup mode")
					}
					request.Lookup = false
					if digest(request) != intent {
						t.Fatal("retry changed request")
					}
					switch scenario {
					case "expired":
						return c.WriteTransactionResult{Status: "not_found"}, nil
					case "third_retry":
						if calls < 4 {
							return c.WriteTransactionResult{}, errDataAdmissionBusy
						}
					case "revoked_late":
						f.auth.loggedOut.Store(true)
						return c.WriteTransactionResult{}, errDataAdmissionBusy
					case "still_busy":
						return c.WriteTransactionResult{}, errDataAdmissionBusy
					}
					return c.WriteTransactionResult{Atomic: true, Committed: true, Status: "committed"}, nil
				})
				h := newExecutionHandler(Config{WorkerContext: ctx, Store: &timingJobStore{preparingMemoryStore: store}, Runner: runner, Authorizer: f.auth, Metadata: f.meta, SessionChecker: f.auth, DataTransactions: data})
				h.runJob(ctx, record)
				saved, err := store.FindID(t.Context(), "tenant", "user", record.Invocation.ID)
				want, status := 1, "committing"
				switch scenario {
				case "success":
					want, status = 2, "succeeded"
				case "still_busy":
					want = 4
				case "third_retry":
					want, status = 4, "succeeded"
				case "expired", "revoked_late":
					want = 2
				}
				if err != nil || calls != want || runner.calls.Load() != 1 || saved.Invocation.Status != status || saved.Invocation.Attempt != 1 {
					t.Fatalf("calls=%d runs=%d status=%s err=%v", calls, runner.calls.Load(), saved.Invocation.Status, err)
				}
			})
		})
	}
}
