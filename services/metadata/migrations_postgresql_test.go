package metadata_test

import (
	"bytes"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLMetadataConstraints(t *testing.T) {
	engine := testMigratedPostgres(t)
	const (
		uniqueViolation = "23505"
		checkViolation  = "23514"
	)
	tenant := "Tenant-" + contracts.NewID()
	other := strings.ToLower(tenant)
	maxKey := bytes.Repeat([]byte{0, 0xff}, 256)
	oversizeKey := append(bytes.Clone(maxKey), 1)

	// Each subtest owns its rows. Restore the transaction after an expected
	// constraint violation so later assertions still execute against PostgreSQL.
	type insertFunc func(wantState, query string, args ...any)
	run := func(name string, check func(*testing.T, *sql.Tx, insertFunc)) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			tx, err := engine.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			insert := func(wantState, query string, args ...any) {
				t.Helper()
				if wantState != "" {
					if _, err := tx.ExecContext(ctx, "SAVEPOINT rejected_insert"); err != nil {
						t.Fatal(err)
					}
				}
				result, err := tx.ExecContext(ctx, query, args...)
				if wantState == "" {
					if err != nil {
						t.Fatal(err)
					}
					if n, err := result.RowsAffected(); err != nil || n != 1 {
						t.Fatalf("insert affected %d rows, want 1: %v", n, err)
					}
					return
				}
				var state interface{ SQLState() string }
				if !errors.As(err, &state) || state.SQLState() != wantState {
					t.Fatalf("want SQLSTATE %s, got %v", wantState, err)
				}
				if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT rejected_insert"); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT rejected_insert"); err != nil {
					t.Fatal(err)
				}
			}
			check(t, tx, insert)
		})
	}

	run("organization names", func(t *testing.T, _ *sql.Tx, insert insertFunc) {
		const org = `INSERT INTO af_meta_organizations (id,tenant_id,kind,parent_id,name,name_key)
 VALUES ($1,$2,$3,$4,$5,$6)`
		key := []byte("目录")
		parent := contracts.NewID()
		insert("", org, parent, tenant, "category", "", "目录", key)
		insert(uniqueViolation, org, contracts.NewID(), tenant, "category", "", "别名", key)
		insert("", org, contracts.NewID(), other, "category", "", "目录", key)
		insert("", org, contracts.NewID(), tenant, "group", "", "目录", key)
		insert("", org, contracts.NewID(), tenant, "group", parent, "目录", key)
		insert(uniqueViolation, org, contracts.NewID(), tenant, "group", parent, "别名", key)
		insert("", org, contracts.NewID(), tenant, "group", contracts.NewID(), "目录", key)
		insert("", org, contracts.NewID(), tenant, "category", "", "边界", maxKey)
		insert(checkViolation, org, contracts.NewID(), tenant, "category", "", "超长", oversizeKey)
	})

	run("definition names", func(t *testing.T, _ *sql.Tx, insert insertFunc) {
		const def = `INSERT INTO af_meta_definitions (id,tenant_id,category_id,group_id,kind,name,name_key)
 VALUES ($1,$2,$3,$4,$5,$6,$7)`
		category, group := contracts.NewID(), contracts.NewID()
		key := []byte("客户")
		insert("", def, contracts.NewID(), tenant, category, group, "schema", "客户", key)
		insert(uniqueViolation, def, contracts.NewID(), tenant, category, contracts.NewID(), "schema", "客户", key)
		insert(uniqueViolation, def, contracts.NewID(), tenant, category, group, "enum", "客户", key)
		insert("", def, contracts.NewID(), tenant, contracts.NewID(), group, "schema", "客户", key)
		insert("", def, contracts.NewID(), other, category, group, "schema", "客户", key)
		insert("", def, contracts.NewID(), tenant, category, group, "schema", "边界", maxKey)
		insert(checkViolation, def, contracts.NewID(), tenant, category, group, "schema", "超长", oversizeKey)
	})

	run("publication intent reuse", func(t *testing.T, _ *sql.Tx, insert insertFunc) {
		const publication = `INSERT INTO af_meta_publications
 (id,tenant_id,definition_id,candidate_json,candidate_digest,previous_digest,status,error_text)
 VALUES ($1,$2,$3,'{}',$4,'','succeeded','')`
		definition, digest := contracts.NewID(), strings.Repeat("a", 64)
		insert("", publication, contracts.NewID(), tenant, definition, digest)
		insert("", publication, contracts.NewID(), tenant, definition, digest)
	})

	for _, tc := range []struct{ name, query string }{
		{"usernames", `INSERT INTO af_identity_users
 (id,tenant_id,username,username_key,display_name,password_hash,enabled,administrator,role_ids,etag)
 VALUES ($1,$2,$3,$4,$3,'unused',TRUE,FALSE,'[]',$5)`},
		{"role names", `INSERT INTO af_identity_roles (id,tenant_id,name,name_key,description,etag)
 VALUES ($1,$2,$3,$4,'',$5)`},
	} {
		run(tc.name, func(t *testing.T, _ *sql.Tx, insert insertFunc) {
			etag := strings.Repeat("b", 64)
			key := []byte("成员A")
			insert("", tc.query, contracts.NewID(), tenant, "成员A", key, etag)
			insert(uniqueViolation, tc.query, contracts.NewID(), tenant, "别名", key, etag)
			insert("", tc.query, contracts.NewID(), other, "成员A", key, etag)
			insert("", tc.query, contracts.NewID(), tenant, "成员a", []byte("成员a"), etag)
			insert("", tc.query, contracts.NewID(), tenant, "边界", maxKey, etag)
			insert(checkViolation, tc.query, contracts.NewID(), tenant, "超长", oversizeKey, etag)
			longTenant := strings.Repeat("租", 42) + "ab"
			insert("", tc.query, contracts.NewID(), longTenant, "成员A", key, etag)
			insert(checkViolation, tc.query, contracts.NewID(), longTenant+"c", "成员A", key, etag)
		})
	}

	run("login budget buckets and binary widths", func(t *testing.T, tx *sql.Tx, insert insertFunc) {
		const budget = `INSERT INTO af_identity_login_budgets
 (bucket_id,key_hash,generation,attempt_count,expires_at) VALUES ($1,$2,$3,0,0)`
		hash := bytes.Repeat([]byte{0, 0xff}, 16)
		generation := bytes.Repeat([]byte{0x80, 0}, 8)
		insert("", budget, 0, hash, generation)
		insert("", budget, 131071, hash, generation)
		insert(uniqueViolation, budget, 0, bytes.Repeat([]byte{1}, 32), generation)
		insert(checkViolation, budget, -1, hash, generation)
		insert(checkViolation, budget, 131072, hash, generation)
		insert(checkViolation, budget, 1, hash[:31], generation)
		insert(checkViolation, budget, 1, append(bytes.Clone(hash), 0), generation)
		insert(checkViolation, budget, 1, hash, generation[:15])
		insert(checkViolation, budget, 1, hash, append(bytes.Clone(generation), 0))
		// The first reservation omits generation, just as identity.loginBudget does.
		const initial = `INSERT INTO af_identity_login_budgets
 (bucket_id,key_hash,attempt_count,expires_at) VALUES ($1,$2,$3,0)`
		insert("", initial, 1, hash, 65535)
		insert(checkViolation, initial, 2, hash, -1)
		insert(checkViolation, initial, 2, hash, 65536)
		var gotHash, gotGeneration []byte
		if err := tx.QueryRowContext(t.Context(), "SELECT key_hash,generation FROM af_identity_login_budgets WHERE bucket_id=0").Scan(&gotHash, &gotGeneration); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotHash, hash) || !bytes.Equal(gotGeneration, generation) {
			t.Fatal("login budget binary values changed on round trip")
		}
		if err := tx.QueryRowContext(t.Context(), "SELECT generation FROM af_identity_login_budgets WHERE bucket_id=1").Scan(&gotGeneration); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotGeneration, make([]byte, 16)) {
			t.Fatal("initial generation must contain 16 zero bytes")
		}
	})
}
