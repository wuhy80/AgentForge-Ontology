package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// In this synthetic workload only, every new request uses a fresh key. A
// successful create replaces the empty claim. Replaying that key runs the
// duplicate UPDATE on a completed receipt. Never log keys, digests, thread
// IDs or event IDs. The transaction event prevents attribution to a later
// transaction reusing the connection, including after rollback.
const markDataCommitSQL = `CREATE TRIGGER af_test_mark_commit BEFORE UPDATE ON af_data_idempotency
 FOR EACH ROW SET @af_test_commit = CONCAT(
 IF(OCTET_LENGTH(OLD.request_hash)=0,'create','replay'), ':', SHA2(NEW.request_key,256), ':',
 (SELECT EVENT_ID FROM performance_schema.events_transactions_current
  WHERE THREAD_ID=PS_CURRENT_THREAD_ID() AND END_EVENT_ID IS NULL AND STATE='ACTIVE'))`

const matchDataCommitSQL = dataCommitProbeSQL + `
 AND s.NESTING_EVENT_TYPE='TRANSACTION'
 AND EXISTS (SELECT 1 FROM performance_schema.user_variables_by_thread u
 WHERE u.THREAD_ID=s.THREAD_ID AND u.VARIABLE_NAME='af_test_commit'
 AND u.VARIABLE_VALUE=CONCAT(?,':',SHA2(?,256),':',s.NESTING_EVENT_ID))`

func readMatchingCommit(ctx context.Context, db *sql.DB, label, key string) (dataCommitProbe, error) {
	if (label != "create" && label != "replay") || key == "" {
		return dataCommitProbe{}, errors.New("invalid commit match parameters")
	}
	p, err := queryCommitProbe(ctx, db, matchDataCommitSQL, label, key)
	if len(p.rows) > 1 {
		return dataCommitProbe{}, errors.New("ambiguous commit match")
	}
	return p, err
}

func enableDataCommitMatching(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	var ok bool
	if err := db.QueryRowContext(ctx, `SELECT LEFT(DATABASE(),22)='security_data_process_'
 AND EXISTS(SELECT 1 FROM performance_schema.setup_consumers WHERE NAME='events_transactions_current' AND ENABLED='YES')
 AND EXISTS(SELECT 1 FROM performance_schema.setup_instruments WHERE NAME='transaction' AND ENABLED='YES')`).Scan(&ok); err != nil || !ok {
		t.Fatal("commit matching requires an isolated database and transaction instrumentation")
	}
	if _, err := readMatchingCommit(ctx, db, "create", "preflight"); err != nil {
		t.Fatal("commit matching query unavailable")
	}
	if _, err := db.ExecContext(ctx, markDataCommitSQL); err != nil {
		t.Fatal("cannot install test-only commit trigger")
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, "DROP TRIGGER af_test_mark_commit"); err != nil {
			t.Error("test-only commit trigger cleanup failed")
		}
	})
	t.Log("data_process_commit_match enabled=true")
}

func TestDataProcessCommitMatch(t *testing.T) {
	for _, tc := range []struct {
		waits, match   string
		valid, enabled bool
	}{
		{"", "", true, false}, {"1", "0", true, false}, {"1", "1", true, true}, {"0", "1", false, false}, {"1", "true", false, false},
	} {
		cfg, err := readDataProcessLoadConfig(func(k string) string {
			switch k {
			case "ONTOLOGY_TEST_DATA_PROCESS_COMMIT_WAITS":
				return tc.waits
			case "ONTOLOGY_TEST_DATA_PROCESS_MATCH_COMMIT":
				return tc.match
			}
			return ""
		})
		if (err == nil) != tc.valid || cfg.matchCommit != tc.enabled {
			t.Fatalf("unexpected match config for %v", tc)
		}
	}
	for _, input := range [][2]string{{"patch", "fixture"}, {"create", ""}} {
		if _, err := readMatchingCommit(t.Context(), nil, input[0], input[1]); err == nil {
			t.Fatal("invalid match accepted")
		}
	}
}

// The enclosing test has already checked the empty database, loopback DSN
// and deliberately delayed binlog commit. No delay is set by the test.
func verifyDataCommitMatch(t *testing.T, ctx context.Context, db *sql.DB, writer *sql.Conn, table string) {
	t.Helper()
	exec := func(conn *sql.Conn, q string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatal("controlled matching fixture write failed")
		}
	}
	exec(writer, "CREATE TABLE af_data_idempotency (id INT PRIMARY KEY,request_key VARBINARY(128), request_hash CHAR(64)) ENGINE=InnoDB")
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, "DROP TABLE af_data_idempotency"); err != nil {
			t.Error("controlled matching fixture cleanup failed")
		}
	})
	exec(writer, "INSERT INTO af_data_idempotency VALUES (1,'fixture',''),(2,'fixture','done')")
	enableDataCommitMatching(t, ctx, db)
	other, err := db.Conn(ctx)
	if err != nil {
		t.Fatal("second controlled writer unavailable")
	}
	defer other.Close()
	defer func() { writer.ExecContext(ctx, "ROLLBACK"); other.ExecContext(ctx, "ROLLBACK") }()
	exec(writer, "START TRANSACTION")
	exec(other, "START TRANSACTION")
	exec(writer, "UPDATE af_data_idempotency SET request_hash='done' WHERE id=1")
	exec(other, "INSERT INTO af_data_idempotency VALUES(2,'fixture','') ON DUPLICATE KEY UPDATE request_key=request_key")
	// A replay is normally a no-op and may skip binlog synchronization.
	// Force a real write on a separate table solely for this delayed control.
	exec(other, "INSERT INTO "+table+" (id) VALUES(3)")
	commit := func(conn *sql.Conn) <-chan error {
		done := make(chan error, 1)
		go func() { _, err := conn.ExecContext(ctx, "COMMIT"); done <- err }()
		return done
	}
	matching := func(label, key string) int {
		t.Helper()
		p, err := readMatchingCommit(ctx, db, label, key)
		if err != nil {
			t.Fatal("ambiguous or unavailable controlled matching result")
		}
		return len(p.rows)
	}
	a, b := commit(writer), commit(other)
	var paired int
	for deadline := time.Now().Add(260 * time.Millisecond); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if matching("create", "unrelated") != 0 {
			t.Fatal("another request was misattributed")
		}
		if matching("create", "fixture") == 1 && matching("replay", "fixture") == 1 {
			paired++
		}
	}
	errA, errB := <-a, <-b
	if errA != nil || errB != nil || paired == 0 {
		t.Fatal("concurrent create and replay commits were not distinguished")
	}
	// Leave a stale replay marker after a rollback. The following unrelated
	// commit uses the same connection and must only be seen by the broad probe.
	exec(writer, "START TRANSACTION")
	exec(writer, "UPDATE af_data_idempotency SET request_hash='changed' WHERE id=1")
	exec(writer, "ROLLBACK")
	exec(writer, "START TRANSACTION")
	exec(writer, "INSERT INTO "+table+" (id) VALUES(2)")
	c := commit(writer)
	var stale int
	for deadline := time.Now().Add(260 * time.Millisecond); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		all, err := readDataCommitProbe(ctx, db)
		if err != nil || matching("replay", "fixture") != 0 || matching("create", "fixture") != 0 {
			t.Fatal("stale connection marker was attributed to an unrelated commit")
		}
		if len(all.rows) == 1 {
			stale++
		}
	}
	if <-c != nil || stale == 0 {
		t.Fatal("unrelated commit not observed")
	}
	t.Logf("commit_match_controlled paired_samples=%d unrelated_samples=%d", paired, stale)
}
