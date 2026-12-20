package data

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// A single handler goroutine owns these counters. Stages accumulate across
// retries. Event SQL and Commit are nested in their respective parent stages.
type createTimingKey struct{}
type createStage int

const (
	createMetadata createStage = iota
	createAuthorize
	createTxBegin
	createGateSQL
	createGateMetadata
	createClaim
	createReceiptRead
	createLookup
	createBuild
	createInsert
	createHistory
	createMentions
	createEvent
	createReceiptSave
	createReauthorize
	createEnumRecheck
	createCommitTail
	createRollbackTail
	createEventSQL
	createCommitCall
)

var createStageNames = [...]string{
	createMetadata: "metadata_us", createAuthorize: "authorize_us",
	createTxBegin: "tx_begin_us", createGateSQL: "gate_sql_us", createGateMetadata: "gate_metadata_us",
	createClaim: "claim_us", createReceiptRead: "receipt_read_us",
	createLookup: "lookup_us", createBuild: "build_us", createInsert: "insert_us",
	createHistory: "history_us", createMentions: "mentions_us", createEvent: "event_us",
	createReceiptSave: "receipt_save_us", createReauthorize: "reauthorize_us", createEnumRecheck: "enum_recheck_us",
	createCommitTail: "commit_tail_us", createRollbackTail: "rollback_tail_us",
	createEventSQL: "event_sql_us", createCommitCall: "commit_call_us",
}

type createTimings struct {
	started, admitted, entered time.Time
	managed, replayed          bool
	attempts                   int
	stages                     [len(createStageNames)]time.Duration
}

func createTiming(ctx context.Context) *createTimings {
	m, _ := ctx.Value(createTimingKey{}).(*createTimings)
	return m
}

func (m *createTimings) stage(stage createStage) func() {
	if m == nil {
		return func() {}
	}
	start := time.Now()
	return func() { m.stages[stage] += time.Since(start) }
}

type createTimingResponse struct {
	http.ResponseWriter
	status int
}

func (w *createTimingResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *createTimingResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

// ProtectResourcesWithCreateTimings wraps the same process-wide limiter as
// ProtectResources. No slot is held while formatting or writing diagnostics.
// Only the single-create handler can confirm a managed target. Rejections
// before that point remain visible through the normal request audit.
func ProtectResourcesWithCreateTimings(next http.Handler, logger *log.Logger) http.Handler {
	if logger == nil {
		return ProtectResources(next)
	}
	protected := ProtectResources(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := createTiming(r.Context()); m != nil {
			m.admitted = time.Now()
		}
		next.ServeHTTP(w, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ok := strings.CutPrefix(r.URL.Path, "/data/schemas/")
		schema, tail, found := strings.Cut(path, "/")
		if r.Method != http.MethodPost || !ok || !found || schema == "" || tail != "instances" {
			protected.ServeHTTP(w, r)
			return
		}
		m := &createTimings{started: time.Now()}
		response := &createTimingResponse{ResponseWriter: w}
		protected.ServeHTTP(response, r.WithContext(context.WithValue(r.Context(), createTimingKey{}, m)))
		if m.managed {
			m.report(logger, response.status, time.Now())
		}
	})
}

func (m *createTimings) report(logger *log.Logger, status int, ended time.Time) {
	// queue includes admission setup. session includes route dispatch.
	// slot includes response publication. Never copy request data into logs.
	var line strings.Builder
	fmt.Fprintf(&line, "data.create_timing status=%d replayed=%t attempts=%d total_us=%d queue_us=%d slot_us=%d session_us=%d",
		status, m.replayed, m.attempts, ended.Sub(m.started).Microseconds(), m.admitted.Sub(m.started).Microseconds(),
		ended.Sub(m.admitted).Microseconds(), m.entered.Sub(m.admitted).Microseconds())
	for i, elapsed := range m.stages {
		fmt.Fprintf(&line, " %s=%d", createStageNames[i], elapsed.Microseconds())
	}
	logger.Print(line.String())
}
