package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// Join only active events in the same thread and nesting chain. No statement
// text, connection IDs, file names or object names leave the database.
const dataCommitProbeSQL = `
SELECT CASE
 WHEN g.EVENT_NAME IS NULL THEN 'unobserved'
 WHEN g.EVENT_NAME='stage/sql/waiting for handler commit' THEN 'handler'
 WHEN g.EVENT_NAME='stage/sql/Waiting for commit lock' THEN 'lock'
 WHEN g.EVENT_NAME='stage/sql/Waiting for Binlog Group Commit ticket' THEN 'ticket'
 WHEN g.EVENT_NAME='stage/sql/Waiting for preceding transaction to commit' THEN 'preceding'
 ELSE 'other' END,
 CASE
 WHEN w.EVENT_NAME IS NULL THEN 'unobserved'
 WHEN w.EVENT_NAME='wait/io/file/innodb/innodb_log_file' THEN 'redo'
 WHEN w.EVENT_NAME='wait/io/file/innodb/innodb_data_file' THEN 'data'
 WHEN w.EVENT_NAME='wait/io/file/sql/binlog' THEN 'binlog'
 WHEN w.EVENT_NAME LIKE 'wait/synch/%' THEN 'sync_object'
 WHEN w.EVENT_NAME LIKE 'wait/lock/%' THEN 'lock'
 ELSE 'other' END,
 CASE WHEN w.EVENT_NAME IS NULL THEN 'unobserved'
 WHEN w.OPERATION IN ('sync','write','read') THEN w.OPERATION ELSE 'other' END,
 s.TIMER_WAIT DIV 1000000, g.TIMER_WAIT DIV 1000000, w.TIMER_WAIT DIV 1000000
 FROM performance_schema.events_statements_current s
 LEFT JOIN performance_schema.events_stages_current g
 ON g.THREAD_ID=s.THREAD_ID AND g.END_EVENT_ID IS NULL
 AND g.NESTING_EVENT_TYPE='STATEMENT' AND g.NESTING_EVENT_ID=s.EVENT_ID
 LEFT JOIN performance_schema.events_waits_current w
 ON w.THREAD_ID=s.THREAD_ID AND w.END_EVENT_ID IS NULL
 AND ((w.NESTING_EVENT_TYPE='STAGE' AND w.NESTING_EVENT_ID=g.EVENT_ID)
 OR (w.NESTING_EVENT_TYPE='STATEMENT' AND w.NESTING_EVENT_ID=s.EVENT_ID))
 WHERE s.EVENT_NAME='statement/sql/commit' AND s.END_EVENT_ID IS NULL
 AND s.CURRENT_SCHEMA=DATABASE()`

type dataCommitObservation struct {
	stage, wait, operation string
	ageUS                  int64
	stageUS, waitUS        sql.NullInt64
}

type dataCommitProbe struct {
	at, elapsed time.Duration
	rows        []dataCommitObservation
}

func checkDataCommitProbe(ctx context.Context, db *sql.DB) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var enabled bool
	err := db.QueryRowContext(ctx, `SELECT
 (SELECT COUNT(*) FROM performance_schema.setup_consumers WHERE ENABLED='YES' AND NAME IN
 ('global_instrumentation','thread_instrumentation','events_statements_current','events_stages_current','events_waits_current'))=5
 AND (SELECT COUNT(*) FROM performance_schema.setup_instruments WHERE ENABLED='YES' AND TIMED='YES'
 AND NAME IN ('statement/sql/commit','stage/sql/waiting for handler commit','wait/io/file/innodb/innodb_log_file',
 'wait/io/file/innodb/innodb_data_file','wait/io/file/sql/binlog'))=5`).Scan(&enabled)
	if err != nil || !enabled {
		return errors.New("current commit instrumentation unavailable")
	}
	_, err = readDataCommitProbe(ctx, db)
	return err
}

func readDataCommitProbe(ctx context.Context, db *sql.DB) (dataCommitProbe, error) {
	return queryCommitProbe(ctx, db, dataCommitProbeSQL)
}

func queryCommitProbe(ctx context.Context, db *sql.DB, query string, args ...any) (dataCommitProbe, error) {
	var p dataCommitProbe
	rows, err := db.QueryContext(ctx, query+" LIMIT 17", args...)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var v dataCommitObservation
		if err := rows.Scan(&v.stage, &v.wait, &v.operation, &v.ageUS, &v.stageUS, &v.waitUS); err != nil {
			return dataCommitProbe{}, err
		}
		if len(p.rows) >= 16 || v.ageUS < 0 {
			return dataCommitProbe{}, errors.New("current commit sample outside budget")
		}
		p.rows = append(p.rows, v)
	}
	return p, rows.Err()
}

// Only the delayed HTTP probe calls this function. Finish the first snapshot
// even if the client finishes during the lock read, then stop taking samples.
func observeDataCommits(ctx context.Context, done <-chan struct{}, origin time.Time, read func(context.Context) (dataCommitProbe, error)) ([]dataCommitProbe, bool) {
	var samples []dataCommitProbe
	for {
		start := time.Now()
		p, err := read(ctx)
		if err != nil {
			return samples, true
		}
		p.at, p.elapsed = start.Sub(origin), time.Since(start)
		samples = append(samples, p)
		if len(samples) == 8 {
			return samples, false
		}
		select {
		case <-done:
			return samples, false
		case <-ctx.Done():
			return samples, true
		case <-time.After(100 * time.Millisecond):
		}
		// If the timer and completion fired together, prefer completion.
		select {
		case <-done:
			return samples, false
		default:
		}
	}
}

func commitTimer(v sql.NullInt64) int64 {
	if !v.Valid || v.Int64 < 0 {
		return -1
	}
	return v.Int64
}

func reportDataCommitProbes(t *testing.T, round int, phase string, events []dataProcessWaitEvent) {
	t.Helper()
	var probes, reads, hits, observations int
	var elapsed time.Duration
	for _, e := range events {
		if e.commitErr {
			t.Errorf("data_process_commit_unavailable round=%d phase=%s replica=%d", round, phase, e.replica)
		}
		if len(e.commits) == 0 {
			continue
		}
		probes++
		for _, p := range e.commits {
			reads++
			elapsed += p.elapsed
			if len(p.rows) > 0 {
				hits++
			}
			for _, v := range p.rows {
				observations++
				if observations <= 32 {
					t.Logf("data_process_commit_active round=%d phase=%s replica=%d http=%s at_us=%d commit_age_us=%d stage=%s stage_us=%d wait=%s op=%s wait_us=%d matched_only=%t",
						round, phase, e.replica, e.label, p.at.Microseconds(), v.ageUS, v.stage, commitTimer(v.stageUS), v.wait, v.operation, commitTimer(v.waitUS), e.matchedOnly)
				}
			}
		}
	}
	t.Logf("data_process_commit_probes round=%d phase=%s slow_http=%d samples=%d with_commit=%d observations=%d omitted=%d read_us=%d", round, phase, probes, reads, hits, observations, max(0, observations-32), elapsed.Microseconds())
}

func TestDataProcessCommitProbe(t *testing.T) {
	for _, raw := range []string{"", "0", "1", "true"} {
		cfg, err := readDataProcessLoadConfig(func(key string) string {
			if key == "ONTOLOGY_TEST_DATA_PROCESS_COMMIT_WAITS" {
				return raw
			}
			return ""
		})
		if (err != nil) != (raw == "true") || cfg.commitWaits != (raw == "1") || cfg.fileWaits || cfg.createTimings {
			t.Fatalf("switch %q", raw)
		}
	}
	done := make(chan struct{})
	close(done)
	samples, failed := observeDataCommits(t.Context(), done, time.Now(), func(context.Context) (dataCommitProbe, error) { return dataCommitProbe{}, nil })
	if failed || len(samples) != 1 || len(samples[0].rows) != 0 {
		t.Fatal("completed request should only capture first observation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	samples, failed = observeDataCommits(ctx, make(chan struct{}), time.Now(), func(context.Context) (dataCommitProbe, error) {
		cancel()
		return dataCommitProbe{}, nil
	})
	if !failed || len(samples) != 1 {
		t.Fatal("expired probe must retain prior samples and signal the incomplete observation")
	}
	samples, failed = observeDataCommits(t.Context(), done, time.Now(), func(context.Context) (dataCommitProbe, error) { return dataCommitProbe{}, errors.New("unavailable") })
	if !failed || len(samples) != 0 || commitTimer(sql.NullInt64{}) != -1 || commitTimer(sql.NullInt64{Valid: true}) != 0 {
		t.Fatal("missing observations must not count as zero waits")
	}
	samples, failed = observeDataCommits(t.Context(), make(chan struct{}), time.Now(), func(context.Context) (dataCommitProbe, error) { return dataCommitProbe{}, nil })
	if failed || len(samples) != 8 {
		t.Fatal("current commit snapshot budget")
	}
}
