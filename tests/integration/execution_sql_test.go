package integration_test

import (
	"database/sql"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/stdlib"
)

func postgresExecutionDB(db *sql.DB) bool {
	_, ok := db.Driver().(*stdlib.Driver)
	return ok
}

// Only test-owned fixture timestamps, stored-state assertions and cleanup.
// Requests and service queries continue to use the real Execution store.
func executionFixtureSQL(db *sql.DB, q string) string {
	if !postgresExecutionDB(db) {
		return q
	}
	q = strings.NewReplacer(
		"JSON_CONTAINS_PATH(schedule_json,'one','$.sessionFingerprint')", "(schedule_json::json -> 'sessionFingerprint') IS NOT NULL",
		"UTC_TIMESTAMP(6)", "statement_timestamp()",
		"UNIX_TIMESTAMP()", "floor(extract(epoch from statement_timestamp()))::bigint",
	).Replace(q)
	for i := 1; strings.Contains(q, "?"); i++ {
		q = strings.Replace(q, "?", "$"+strconv.Itoa(i), 1)
	}
	return q
}
