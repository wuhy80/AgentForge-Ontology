package integration_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

func TestDataProcessCommitProbeMySQL(t *testing.T) {
	dsn := os.Getenv("ONTOLOGY_TEST_COMMIT_PROBE_DSN")
	if dsn == "" {
		t.Skip("commit probe fixture not configured")
	}
	if checkDataProcessDSN(dsn) != nil {
		t.Fatal("unsafe commit probe fixture")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal("cannot open commit probe fixture")
	}
	t.Cleanup(func() { db.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	var logBin, delayUS, tables int
	if err := db.QueryRowContext(ctx, `SELECT @@global.log_bin, @@global.binlog_group_commit_sync_delay,
		(SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE())`).
		Scan(&logBin, &delayUS, &tables); err != nil {
		t.Fatal("cannot verify commit probe fixture")
	}
	if logBin != 1 || delayUS < 300_000 || delayUS > 500_000 || tables != 0 {
		t.Fatal("fresh isolated slow-commit fixture required")
	}
	if checkDataCommitProbe(ctx, db) != nil {
		t.Fatal("missing current commit instruments")
	}
	before, err := readDataCommitProbe(ctx, db)
	if err != nil || len(before.rows) != 0 {
		t.Fatal("cannot establish idle commit baseline")
	}

	// A regular InnoDB table makes the write participate in binlog group commit.
	table := "commit_probe_" + rand.Text()
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (id INT PRIMARY KEY) ENGINE=InnoDB"); err != nil {
		t.Fatal("cannot create commit probe table")
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := db.ExecContext(cleanup, "DROP TABLE "+table); err != nil {
			t.Error("cannot clean up commit probe table")
		}
	})

	// Pin the transaction so COMMIT itself can use ExecContext with a deadline.
	writer, err := db.Conn(ctx)
	if err != nil {
		t.Fatal("cannot acquire commit connection")
	}
	defer writer.Close()
	if _, err := writer.ExecContext(ctx, "START TRANSACTION"); err != nil {
		t.Fatal("cannot begin commit probe transaction")
	}
	committed := false
	defer func() {
		if !committed {
			rollback, stop := context.WithTimeout(context.Background(), 2*time.Second)
			defer stop()
			writer.ExecContext(rollback, "ROLLBACK")
		}
	}()
	if _, err := writer.ExecContext(ctx, "INSERT INTO "+table+" (id) VALUES (1)"); err != nil {
		t.Fatal("commit probe insert failed")
	}

	waits := dataProcessWaitSamples{origin: time.Now(), commitWaits: true}
	stop := waits.watch(ctx, db, 0, "create", waits.origin, "")
	done := make(chan struct{})
	var elapsed time.Duration
	go func() {
		defer close(done)
		defer stop()
		start := time.Now()
		_, err := writer.ExecContext(ctx, "COMMIT")
		elapsed = time.Since(start)
		committed = err == nil
	}()
	defer func() {
		cancel()
		<-done
		waits.pending.Wait()
	}()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var samples, hits int
	var peakUS int64
poll:
	for {
		select {
		case <-done:
			break poll
		case <-ctx.Done():
			t.Fatal("commit probe timed out")
		case <-ticker.C:
			probe, err := readDataCommitProbe(ctx, db)
			if err != nil {
				t.Fatal("commit probe sampling failed")
			}
			samples++
			for _, row := range probe.rows {
				if row.stage == "handler" {
					peakUS = max(peakUS, row.ageUS)
					if row.ageUS >= 100_000 {
						hits++
					}
				}
			}
		}
	}
	if !committed {
		t.Fatal("commit probe transaction failed")
	}
	waits.report(t, 0, "controlled")
	var observed bool
	for _, event := range waits.events {
		for _, p := range event.commits {
			for _, v := range p.rows {
				observed = observed || v.stage == "handler" && v.ageUS >= 100_000
			}
		}
	}
	if !observed {
		t.Fatal("delayed HTTP probe missed the controlled commit")
	}
	var count, id int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*), MIN(id) FROM "+table).Scan(&count, &id); err != nil || count != 1 || id != 1 {
		t.Fatal("committed row verification failed")
	}
	after, err := readDataCommitProbe(ctx, db)
	if err != nil {
		t.Fatal("post-commit probe failed")
	}
	t.Logf("samples=%d hits=%d peak_us=%d commit_us=%d", samples, hits, peakUS, elapsed.Microseconds())
	if hits == 0 || len(after.rows) != 0 {
		t.Fatal("expected a slow handler observation followed by an idle probe")
	}
	verifyDataCommitMatch(t, ctx, db, writer, table)
}
