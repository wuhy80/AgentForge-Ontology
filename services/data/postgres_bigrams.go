package data

import (
	"context"
	"database/sql"
	"errors"
)

// Use Unicode characters, not bytes. Tokenize in one pass before deduplication:
// a substring at each position would repeatedly scan long UTF-8 inputs.
// The expression index only selects candidates. Substring checks handle
// character order and repeated characters.
const postgresBigramBody = `SELECT ARRAY(
 SELECT DISTINCT pair COLLATE "C"
 FROM (
  SELECT ch || pg_catalog.lead(ch) OVER (ORDER BY n) AS pair
  FROM pg_catalog.string_to_table($1, NULL) WITH ORDINALITY AS letters(ch,n)
 ) pairs
 WHERE pair IS NOT NULL
 ORDER BY 1
)`

const postgresBigramDDL = `CREATE FUNCTION public.af_data_bigrams(text) RETURNS text[]
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SET search_path = pg_catalog
AS $af$` + postgresBigramBody + `$af$`

// CheckPostgreSQLMigration verifies the installed search function inside the
// migration transaction, including journal-only replays.
func CheckPostgreSQLMigration(ctx context.Context, tx *sql.Tx) error {
	return verifyPostgresBigramFunction(ctx, tx)
}

// CREATE OR REPLACE can change an expression index's semantics without
// invalidating the index. Check the installed implementation as well as its ID.
func verifyPostgresBigramFunction(ctx context.Context, tx *sql.Tx) error {
	var valid bool
	err := tx.QueryRowContext(ctx, `SELECT p.prokind='f' AND p.provolatile='i'
   AND p.proisstrict AND NOT p.prosecdef AND NOT p.proretset AND p.proparallel='s'
   AND p.prorettype='pg_catalog.text[]'::pg_catalog.regtype
   AND p.prolang=(SELECT oid FROM pg_catalog.pg_language WHERE lanname='sql')
   AND p.proconfig IS NOT DISTINCT FROM ARRAY['search_path=pg_catalog'] AND p.prosrc=$1 AND p.prosqlbody IS NULL
   FROM pg_catalog.pg_proc p
   WHERE p.oid=pg_catalog.to_regprocedure('public.af_data_bigrams(text)')`, postgresBigramBody).Scan(&valid)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !valid {
		return pgManagedCatalogMismatch()
	}
	return err
}
