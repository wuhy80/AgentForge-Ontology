package data

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

func pgManagedCatalogMismatch() error {
	return problem(422, "physical_schema_changed", "托管表物理结构与发布定义不一致")
}

// The caller owns the transaction. Keep conflicting DDL out until it commits,
// without blocking ordinary reads and writes on an existing endpoint table.
func verifyPostgresManagedTable(ctx context.Context, tx *sql.Tx, spec pgManagedTable) error {
	// Do not follow a view or its dependencies when acquiring the table lock.
	var oid int64
	err := tx.QueryRowContext(ctx, `SELECT r.oid::bigint
		FROM pg_catalog.pg_class r JOIN pg_catalog.pg_namespace n ON n.oid=r.relnamespace
		WHERE n.nspname='public' AND r.relname=$1 AND r.relkind='r'`, spec.name).Scan(&oid)
	if errors.Is(err, sql.ErrNoRows) {
		return pgManagedCatalogMismatch()
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "LOCK TABLE ONLY public."+pgManagedIdent(spec.name)+" IN SHARE UPDATE EXCLUSIVE MODE"); err != nil {
		var state interface{ SQLState() string }
		if errors.As(err, &state) && (state.SQLState() == "42P01" || state.SQLState() == "42809") {
			return pgManagedCatalogMismatch()
		}
		return err
	}

	// Recheck identity after locking. Inbound Link FKs install internal triggers
	// on Schema tables, so only reject user triggers and disabled FK enforcement.
	var plain bool
	err = tx.QueryRowContext(ctx, `SELECT r.relkind='r' AND r.relpersistence='p' AND am.amname='heap'
		AND NOT r.relispartition AND NOT r.relrowsecurity AND NOT r.relforcerowsecurity
		AND NOT EXISTS (SELECT FROM pg_catalog.pg_inherits WHERE inhrelid=r.oid OR inhparent=r.oid)
		AND NOT EXISTS (SELECT FROM pg_catalog.pg_policy WHERE polrelid=r.oid)
		AND NOT EXISTS (SELECT FROM pg_catalog.pg_rewrite WHERE ev_class=r.oid)
		AND NOT EXISTS (SELECT FROM pg_catalog.pg_trigger WHERE tgrelid=r.oid AND (NOT tgisinternal OR tgenabled<>'O'))
		AND NOT EXISTS (SELECT FROM pg_catalog.pg_constraint WHERE conrelid=r.oid
			AND (contype NOT IN ('p','f') OR NOT convalidated OR condeferrable OR condeferred))
		FROM pg_catalog.pg_class r JOIN pg_catalog.pg_namespace n ON n.oid=r.relnamespace
		JOIN pg_catalog.pg_am am ON am.oid=r.relam
		WHERE r.oid=$1::oid AND n.nspname='public' AND r.relname=$2`, oid, spec.name).Scan(&plain)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !plain {
		return pgManagedCatalogMismatch()
	}
	if err != nil {
		return err
	}
	if err := verifyPGManagedColumns(ctx, tx, oid, spec); err != nil {
		return err
	}
	if err := verifyPGManagedIndexes(ctx, tx, oid, spec.indexes); err != nil {
		return err
	}
	return verifyPGManagedForeignKeys(ctx, tx, oid, spec.foreignKeys)
}

func verifyPGManagedColumns(ctx context.Context, tx *sql.Tx, oid int64, spec pgManagedTable) error {
	expected := spec.columns
	// Only inherited user columns can legitimately have a different physical
	// order after an ancestor addition. Keep all system columns positional.
	var inherited map[string]pgManagedColumn
	if spec.inherited {
		inherited = make(map[string]pgManagedColumn)
		for _, col := range expected[3:] {
			inherited[col.name] = col
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.attname, pg_catalog.format_type(a.atttypid,a.atttypmod),
		NOT a.attnotnull, a.attcollation<>0,
		(a.attcollation=0 OR a.attcollation='pg_catalog."C"'::pg_catalog.regcollation)
			AND NOT a.atthasdef AND a.attgenerated='' AND a.attidentity=''
		FROM pg_catalog.pg_attribute a
		WHERE a.attrelid=$1::oid AND a.attnum>0 AND NOT a.attisdropped ORDER BY a.attnum`, oid)
	if err != nil {
		return err
	}
	defer rows.Close()
	pos := 0
	for rows.Next() {
		var got pgManagedColumn
		var plain bool
		if err := rows.Scan(&got.name, &got.dataType, &got.nullable, &got.binaryCollation, &plain); err != nil {
			return err
		}
		if !plain || pos >= len(expected) {
			return pgManagedCatalogMismatch()
		}
		want := expected[pos]
		if spec.inherited && pos >= 3 {
			want = inherited[got.name]
			delete(inherited, got.name)
		}
		if got != want {
			return pgManagedCatalogMismatch()
		}
		pos++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if pos != len(expected) {
		return pgManagedCatalogMismatch()
	}
	return nil
}

func verifyPGManagedIndexes(ctx context.Context, tx *sql.Tx, oid int64, expected []pgManagedIndex) error {
	for _, index := range expected {
		if index.fulltext {
			if err := verifyPostgresBigramFunction(ctx, tx); err != nil {
				return err
			}
			break
		}
	}
	// pg_index vectors start at zero. Option zero means ASC NULLS LAST.
	// Expression keys have attnum zero. Return their expression in the same
	// slot as a plain key's name, casting name to text to avoid truncation.
	// pg_get_expr can omit the schema, so also check the function OID.
	rows, err := tx.QueryContext(ctx, `SELECT x.relname, k.pos,
		COALESCE(a.attname::text, pg_catalog.pg_get_expr(i.indexprs,i.indrelid), ''), i.indisunique, i.indisprimary,
		i.indisvalid AND i.indisready AND i.indislive AND i.indimmediate
		AND NOT i.indisexclusion AND NOT i.indnullsnotdistinct
		AND i.indpred IS NULL AND i.indnatts=i.indnkeyatts AND i.indoption[k.pos]=0
		AND op.opcdefault AND op.opcmethod=x.relam AND op.opcnamespace='pg_catalog'::pg_catalog.regnamespace
		AND (
			(am.amname='btree' AND i.indexprs IS NULL AND i.indcollation[k.pos]=a.attcollation)
			OR (am.amname='gin' AND i.indnkeyatts=1 AND i.indkey[0]=0 AND i.indexprs IS NOT NULL
				AND op.opcname='array_ops' AND i.indcollation[0]='pg_catalog."C"'::pg_catalog.regcollation
				AND EXISTS (SELECT FROM pg_catalog.pg_depend d
					WHERE d.classid='pg_catalog.pg_class'::pg_catalog.regclass AND d.objid=i.indexrelid
					AND d.refclassid='pg_catalog.pg_proc'::pg_catalog.regclass AND d.deptype='n'
					AND d.refobjid=pg_catalog.to_regprocedure('public.af_data_bigrams(text)')))
		)
		FROM pg_catalog.pg_index i JOIN pg_catalog.pg_class x ON x.oid=i.indexrelid
		JOIN pg_catalog.pg_am am ON am.oid=x.relam
		CROSS JOIN LATERAL pg_catalog.generate_series(0,i.indnatts-1) AS k(pos)
		LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=i.indkey[k.pos]
		LEFT JOIN pg_catalog.pg_opclass op ON op.oid=i.indclass[k.pos]
		WHERE i.indrelid=$1::oid ORDER BY x.relname,k.pos`, oid)
	if err != nil {
		return err
	}
	defer rows.Close()
	indexes := make(map[string]pgManagedIndex, len(expected))
	for _, index := range expected {
		indexes[index.name] = index
	}
	for rows.Next() {
		var name, key string
		var pos int
		var unique, primary bool
		var valid sql.NullBool
		if err := rows.Scan(&name, &pos, &key, &unique, &primary, &valid); err != nil {
			return err
		}
		want, ok := indexes[name]
		if !ok || !valid.Valid || !valid.Bool || primary != want.primary || unique != (want.unique || want.primary) ||
			!want.matchesKey(pos, key) {
			return pgManagedCatalogMismatch()
		}
		if pos == len(want.columns)-1 {
			delete(indexes, name)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(indexes) != 0 {
		return pgManagedCatalogMismatch()
	}
	return nil
}

func (index pgManagedIndex) matchesKey(pos int, key string) bool {
	if pos < 0 || pos >= len(index.columns) {
		return false
	}
	column := index.columns[pos]
	if !index.fulltext {
		return key == column
	}
	// PostgreSQL elides the no-op cast on text and deparses a varchar
	// argument as (column)::text. Match the entire call, including its field.
	key = strings.TrimPrefix(key, "public.")
	return len(index.columns) == 1 && (key == "af_data_bigrams("+column+")" ||
		key == "af_data_bigrams(("+column+")::text)" || key == "af_data_bigrams("+column+"::text)")
}

func verifyPGManagedForeignKeys(ctx context.Context, tx *sql.Tx, oid int64, expected []pgManagedForeignKey) error {
	rows, err := tx.QueryContext(ctx, `SELECT f.conname, COALESCE(endpoint.attname,''), target.relname,
		n.nspname='public' AND target.relkind='r'
		AND cardinality(f.conkey)=2 AND cardinality(f.confkey)=2
		AND local_tenant.attname='tenant_id' AND remote_tenant.attname='tenant_id' AND remote_id.attname='id'
		AND f.confmatchtype='s' AND f.confdeltype='r' AND f.confupdtype='r'
		AND NOT EXISTS (SELECT FROM pg_catalog.pg_trigger WHERE tgconstraint=f.oid AND tgenabled<>'O')
		FROM pg_catalog.pg_constraint f
		JOIN pg_catalog.pg_class target ON target.oid=f.confrelid
		JOIN pg_catalog.pg_namespace n ON n.oid=target.relnamespace
		LEFT JOIN pg_catalog.pg_attribute local_tenant ON local_tenant.attrelid=f.conrelid AND local_tenant.attnum=f.conkey[1]
		LEFT JOIN pg_catalog.pg_attribute endpoint ON endpoint.attrelid=f.conrelid AND endpoint.attnum=f.conkey[2]
		LEFT JOIN pg_catalog.pg_attribute remote_tenant ON remote_tenant.attrelid=f.confrelid AND remote_tenant.attnum=f.confkey[1]
		LEFT JOIN pg_catalog.pg_attribute remote_id ON remote_id.attrelid=f.confrelid AND remote_id.attnum=f.confkey[2]
		WHERE f.conrelid=$1::oid AND f.contype='f'`, oid)
	if err != nil {
		return err
	}
	defer rows.Close()
	keys := make(map[string]pgManagedForeignKey, len(expected))
	for _, key := range expected {
		keys[key.name] = key
	}
	for rows.Next() {
		var got pgManagedForeignKey
		var valid sql.NullBool
		if err := rows.Scan(&got.name, &got.column, &got.target, &valid); err != nil {
			return err
		}
		if !valid.Valid || !valid.Bool || keys[got.name] != got {
			return pgManagedCatalogMismatch()
		}
		delete(keys, got.name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(keys) != 0 {
		return pgManagedCatalogMismatch()
	}
	return nil
}
