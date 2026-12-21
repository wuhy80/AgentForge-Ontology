package postgresql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func TestPostgreSQLTransactions(t *testing.T) {
	engine := testEngine(t)
	db := engine.DB()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	// A regular table lets independent transactions observe the same commits.
	// Keep the identifier lowercase so raw SQL and GORM quoting agree.
	table := "af_pg_tx_" + strings.ToLower(rand.Text())
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+` (
		id text PRIMARY KEY, label text NOT NULL, amount numeric(38,12),
		huge numeric(38,0), counter bigint, note text, occurred_at timestamptz(6)
	)`); err != nil {
		t.Fatal("create transaction fixture failed")
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := db.ExecContext(cleanup, "DROP TABLE "+table); err != nil {
			t.Error("drop transaction fixture failed")
		}
	})

	isolation := func(t *testing.T, q storage.QueryRower) {
		t.Helper()
		var level string
		if err := q.QueryRowContext(ctx, "SHOW transaction_isolation").Scan(&level); err != nil || level != "read committed" {
			t.Fatal("expected READ COMMITTED")
		}
	}
	count := func(t *testing.T, q storage.QueryRower, id string, want int) {
		t.Helper()
		var got int
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE id=$1", id).Scan(&got); err != nil || got != want {
			t.Fatalf("unexpected visibility for %s: got %d, want %d", id, got, want)
		}
	}
	type record struct {
		ID, Label, Amount, Huge string
		Counter                 int64
		Note                    *string
		OccurredAt              time.Time
	}
	item := record{
		ID: "orm", Label: "中文🙂 O'Brien $1 ?",
		Amount: "-12345678901234567890123456.123456789012",
		Huge:   "99999999999999999999999999999999999999", Counter: 9223372036854775807,
		OccurredAt: time.Date(2026, 12, 20, 15, 4, 5, 123456000, time.FixedZone("UTC+8", 8*3600)),
	}
	checkRecord := func(t *testing.T, q storage.QueryRower, label string) {
		t.Helper()
		var got record
		err := q.QueryRowContext(ctx, "SELECT label,amount,huge,counter,note,occurred_at FROM "+table+" WHERE id=$1", item.ID).
			Scan(&got.Label, &got.Amount, &got.Huge, &got.Counter, &got.Note, &got.OccurredAt)
		if err != nil || got.Label != label || got.Amount != item.Amount || got.Huge != item.Huge ||
			got.Counter != item.Counter || got.Note != nil || !got.OccurredAt.Equal(item.OccurredAt) {
			t.Fatal("UTF-8, exact numeric values, NULL or microsecond timestamp changed")
		}
	}
	insert := "INSERT INTO " + table + " (id,label) VALUES ($1,$2)"

	t.Run("commit and statement visibility", func(t *testing.T) {
		const changed = "已核对 '精确值' 🚀"
		err := engine.WithTx(ctx, func(observer *sql.Tx) error {
			isolation(t, observer)
			count(t, observer, item.ID, 0)
			err := engine.WithSession(ctx, func(s *storage.Session) error {
				isolation(t, s)
				row := item
				if err := s.Create(table, &row); err != nil {
					return err
				}
				checkRecord(t, s, item.Label)
				if _, err := s.ExecContext(ctx, "UPDATE "+table+" SET label=$1 WHERE id=$2 AND label=$3", changed, item.ID, item.Label); err != nil {
					return err
				}
				checkRecord(t, s, changed)
				count(t, observer, item.ID, 0)
				return nil
			})
			if err != nil {
				return err
			}
			// A second statement in the same observer sees the new commit.
			checkRecord(t, observer, changed)
			_, err = observer.ExecContext(ctx, insert, "sql", changed)
			if err == nil {
				count(t, db, "sql", 0)
			}
			return err
		})
		if err != nil {
			t.Fatal("mixed transaction commit failed")
		}
		checkRecord(t, db, changed)
		count(t, db, "sql", 1)
	})

	t.Run("callback rollback", func(t *testing.T) {
		rejected := errors.New("reject mixed write")
		err := engine.WithSession(ctx, func(s *storage.Session) error {
			if _, err := s.ExecContext(ctx, insert, "rollback-sql", item.Label); err != nil {
				return err
			}
			row := item
			row.ID = "rollback-orm"
			if err := s.Create(table, &row); err != nil {
				return err
			}
			count(t, s, row.ID, 1)
			count(t, s, "rollback-sql", 1)
			return rejected
		})
		if !errors.Is(err, rejected) {
			t.Fatal("callback rejection was lost")
		}
		count(t, db, "rollback-orm", 0)
		count(t, db, "rollback-sql", 0)
	})

	t.Run("panic rollback", func(t *testing.T) {
		marker := errors.New("transaction panic")
		func() {
			defer func() {
				if recover() != marker {
					t.Fatal("transaction did not propagate the original panic")
				}
			}()
			_ = engine.WithTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, insert, "panic", item.Label); err != nil {
					return err
				}
				panic(marker)
			})
		}()
		count(t, db, "panic", 0)
	})

	t.Run("unique violation rolls back both writes", func(t *testing.T) {
		err := engine.WithSession(ctx, func(s *storage.Session) error {
			if _, err := s.ExecContext(ctx, insert, "duplicate", item.Label); err != nil {
				return err
			}
			row := item
			row.ID = "duplicate"
			return s.Create(table, &row)
		})
		var state interface{ SQLState() string }
		if !errors.As(err, &state) || state.SQLState() != "23505" {
			t.Fatal("expected PostgreSQL unique violation")
		}
		count(t, db, "duplicate", 0)
	})

	t.Run("disconnect before commit and recover", func(t *testing.T) {
		control, err := db.Conn(ctx)
		if err != nil {
			t.Fatal("reserve control connection failed")
		}
		defer control.Close()
		var pid int
		var interrupted error
		err = engine.WithTx(ctx, func(tx *sql.Tx) error {
			var marker string
			if err := tx.QueryRowContext(ctx, "SELECT pg_backend_pid(),set_config('application_name',$1,true)", table).
				Scan(&pid, &marker); err != nil || pid <= 0 || marker != table {
				t.Fatal("could not identify the current transaction backend")
			}
			if _, err := tx.ExecContext(ctx, insert, "interrupted", item.Label); err != nil {
				return err
			}
			count(t, tx, "interrupted", 1)
			// Target only the still-pinned writer with our transaction-local
			// marker. Wait for backend exit before checking rollback.
			var stopped bool
			err := control.QueryRowContext(ctx, `SELECT pg_terminate_backend(pid, 5000)
				FROM pg_stat_activity WHERE pid=$1 AND pid<>pg_backend_pid()
				AND datname=current_database() AND usename=current_user
				AND backend_type='client backend' AND application_name=$2`, pid, table).Scan(&stopped)
			if err != nil || !stopped {
				t.Fatal("could not stop the marked transaction backend")
			}
			_, interrupted = tx.ExecContext(ctx, "SELECT 1")
			return interrupted
		})
		if interrupted == nil || !errors.Is(err, interrupted) || ctx.Err() != nil {
			t.Fatal("connection loss did not abort the active transaction")
		}
		count(t, control, "interrupted", 0)
		err = engine.WithTx(ctx, func(tx *sql.Tx) error {
			isolation(t, tx)
			var next int
			if err := tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&next); err != nil || next == pid {
				t.Fatal("pool did not supply a healthy replacement backend")
			}
			_, err := tx.ExecContext(ctx, insert, "interrupted", "恢复")
			return err
		})
		if err != nil {
			t.Fatal("new transaction after connection loss failed")
		}
		count(t, control, "interrupted", 1)
	})
}
