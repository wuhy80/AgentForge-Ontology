package integration_test

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// The isolated server can have several overlapping requests. These are
// instantaneous wait pairs, not counts attributed to a particular HTTP call.
// Never fetch SQL text, lock keys, identifiers or business values.
type dataLockCounts struct {
	gates, otherData, outsideData, unknown int64
}

func sampleDataLockWaits(ctx context.Context, db *sql.DB) (dataLockCounts, error) {
	var result dataLockCounts
	err := db.QueryRowContext(ctx, `SELECT
        COUNT(CASE WHEN l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME='af_data_gates' THEN 1 END),
        COUNT(CASE WHEN l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME<>'af_data_gates' THEN 1 END),
        COUNT(CASE WHEN l.OBJECT_SCHEMA<>DATABASE() THEN 1 END),
        COUNT(CASE WHEN l.OBJECT_SCHEMA IS NULL OR (l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME IS NULL) THEN 1 END)
        FROM performance_schema.data_lock_waits w
        LEFT JOIN performance_schema.data_locks l ON l.ENGINE=w.ENGINE AND l.ENGINE_LOCK_ID=w.REQUESTING_ENGINE_LOCK_ID`).
		Scan(&result.gates, &result.otherData, &result.outsideData, &result.unknown)
	return result, err
}

// A known waiter distinguishes an idle server from an empty/unavailable view.
// Use only the disposable fixture. Both connections roll back before warmup.
func verifyDataProcessWaitEvidence(t *testing.T, ctx context.Context, db *sql.DB, fixture *dataProcessFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lock := func(tx *sql.Tx, clause string) error {
		var one int
		return tx.QueryRowContext(ctx, "SELECT 1 FROM af_data_gates WHERE tenant_id=? AND definition_id=? "+clause,
			fixture.tenant, fixture.model.Definition.ID).Scan(&one)
	}
	owner, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal("open lock evidence owner")
	}
	defer owner.Rollback()
	if lock(owner, "FOR UPDATE") != nil {
		t.Fatal("hold isolated admission row")
	}
	reader, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal("open lock evidence reader")
	}
	defer reader.Rollback()
	done := make(chan error, 1)
	go func() { done <- lock(reader, "FOR SHARE") }()
	defer func() {
		_ = owner.Rollback()
		if <-done != nil {
			t.Error("isolated reader did not resume")
		}
	}()
	for {
		counts, err := sampleDataLockWaits(ctx, db)
		if err != nil {
			t.Fatal("lock wait evidence unavailable")
		}
		if counts.gates > 0 {
			t.Logf("data_process_wait_probe gate_pairs=%d", counts.gates)
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("isolated wait was not observable")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

type dataProcessWaitSamples struct {
	commitWaits bool
	origin      time.Time
	pending     sync.WaitGroup
	mu          sync.Mutex
	events      []dataProcessWaitEvent
}
type dataProcessWaitEvent struct {
	commits          []dataCommitProbe
	commitErr        bool
	matchedOnly      bool
	replica          int
	label            string
	at, age, elapsed time.Duration
	counts           dataLockCounts
	ok               bool
}

// No diagnostic request on the fast path. A delayed probe never holds the HTTP
// client slot and joins only after all scenarios have drained.
func (s *dataProcessWaitSamples) watch(ctx context.Context, db *sql.DB, replica int, label string, start time.Time, probeKey string) func() {
	s.pending.Add(1)
	var done chan struct{}
	if s.commitWaits && (label == "create" || label == "replay") {
		done = make(chan struct{})
	}
	timer := time.AfterFunc(c.MaxDataQueueWaitMS*time.Millisecond, func() {
		defer s.pending.Done()
		probeCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		began := time.Now()
		counts, err := sampleDataLockWaits(probeCtx, db)
		event := dataProcessWaitEvent{replica: replica, label: label, at: began.Sub(s.origin), age: began.Sub(start), elapsed: time.Since(began), counts: counts, ok: err == nil}
		if done != nil {
			event.matchedOnly = probeKey != ""
			event.commits, event.commitErr = observeDataCommits(probeCtx, done, s.origin, func(ctx context.Context) (dataCommitProbe, error) {
				if event.matchedOnly {
					return readMatchingCommit(ctx, db, label, probeKey)
				}
				return readDataCommitProbe(ctx, db)
			})
		}
		s.mu.Lock()
		s.events = append(s.events, event)
		s.mu.Unlock()
	})
	return func() {
		if done != nil {
			close(done)
		}
		if timer.Stop() {
			s.pending.Done()
		}
	}
}

func (s *dataProcessWaitSamples) report(t *testing.T, round int, phase string) {
	s.pending.Wait()
	if s.commitWaits {
		reportDataCommitProbes(t, round, phase, s.events)
	}
	for _, e := range s.events {
		if !e.ok {
			t.Errorf("data_process_slow round=%d phase=%s replica=%d http=%s waits=unavailable", round, phase, e.replica, e.label)
			continue
		}
		t.Logf("data_process_slow round=%d phase=%s replica=%d http=%s elapsed_ms=%d request_age_ms=%d probe_ms=%d gate_pairs=%d other_data_pairs=%d outside_data_pairs=%d unknown_pairs=%d",
			round, phase, e.replica, e.label, e.at.Milliseconds(), e.age.Milliseconds(), e.elapsed.Milliseconds(), e.counts.gates, e.counts.otherData, e.counts.outsideData, e.counts.unknown)
	}
}
