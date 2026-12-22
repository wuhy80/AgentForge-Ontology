package data

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPGAdditionDuplicateQuery(t *testing.T) {
	old := pgDDLTestSchema()
	code, quantity := old.Schema.Properties[0].ID, old.Schema.Properties[1].ID
	constant, flag, absent, null, copied := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	added := map[string]c.Property{
		constant: {ID: constant, Default: raw("默认 ' ? $1")},
		flag:     {ID: flag, Default: raw(false)},
		absent:   {ID: absent, Nullable: true},
		null:     {ID: null, Nullable: true, Default: []byte(" \tnull\n")},
		copied:   {ID: copied, Nullable: true, BackfillFromFieldID: quantity},
	}
	table := tableName(old.ID)
	for _, tc := range []struct {
		name   string
		fields []string
		groups []string
	}{
		{"existing", []string{quantity, code}, []string{quantity, code}},
		{"constant", []string{constant, flag}, []string{}},
		{"mixed", []string{constant, code}, []string{code}},
		{"copy", []string{copied}, []string{quantity}},
		{"copyAndConstant", []string{copied, flag}, []string{quantity}},
		{"copyAndExisting", []string{code, copied}, []string{code, quantity}},
		{"copyAndSource", []string{quantity, copied}, []string{quantity}},
		{"implicitNull", []string{absent, code}, nil},
		{"explicitNull", []string{copied, null}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := pgAdditionDuplicateQuery(table, c.Index{Unique: true, FieldIDs: tc.fields}, added)
			if tc.groups == nil {
				if query != "" {
					t.Fatal("a NULL component must skip the duplicate scan")
				}
				return
			}
			where, group := `"tenant_id"=$1`, `"tenant_id"`
			for _, id := range tc.groups {
				column := pgManagedIdent(columnName(id))
				where += " AND " + column + " IS NOT NULL"
				group += "," + column
			}
			want := "SELECT EXISTS (SELECT 1 FROM ONLY public." + pgManagedIdent(table) +
				" WHERE " + where + " GROUP BY " + group + " HAVING COUNT(*)>1)"
			if query != want {
				t.Fatalf("got %q, want %q", query, want)
			}
		})
	}
}

// Exercise the real sql.Tx entry point without a server or a registered driver.
type pgPreflightProbe struct {
	catalogFixtureConn
	query func(string, []driver.NamedValue) (driver.Rows, error)
}

func (p *pgPreflightProbe) Connect(context.Context) (driver.Conn, error) { return p, nil }
func (*pgPreflightProbe) Driver() driver.Driver                          { return sourceVersionFixtureDriver{} }
func (p *pgPreflightProbe) Begin() (driver.Tx, error)                    { return p, nil }
func (*pgPreflightProbe) Rollback() error                                { return nil }
func (*pgPreflightProbe) Commit() error                                  { return errors.New("unexpected commit") }
func (p *pgPreflightProbe) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return p.query(query, args)
}

func TestPreflightPGAddition(t *testing.T) {
	old := pgDDLTestSchema()
	old.TenantID = "tenant ' ? $1"
	code, quantity := old.Schema.Properties[0].ID, old.Schema.Properties[1].ID
	copyField := c.Property{ID: c.NewID(), DataType: "int64", Nullable: true, BackfillFromFieldID: quantity}
	empty := c.Property{ID: c.NewID(), DataType: "int64", Nullable: true}
	addition := c.SchemaAddition{
		Properties: []c.Property{copyField, empty},
		Indexes: []c.Index{
			{ID: c.NewID(), FieldIDs: []string{quantity}},
			{ID: c.NewID(), FieldIDs: []string{empty.ID, code}, Unique: true},
			{ID: c.NewID(), FieldIDs: []string{code, copyField.ID}, Unique: true},
		},
	}
	invalidCopy := copyField
	invalidCopy.BackfillFromFieldID = empty.ID
	failure := errors.New("read failure")
	for _, tc := range []struct {
		name          string
		plan          c.SchemaAddition
		occupied      bool
		duplicate     bool
		failAt, calls int
		status        int
		code          string
	}{
		{name: "noNewIndexes", plan: c.SchemaAddition{Properties: addition.Properties}},
		{name: "copyFromNewField", plan: c.SchemaAddition{Properties: []c.Property{empty, invalidCopy}, Indexes: addition.Indexes},
			status: 422, code: "invalid_schema_backfill"},
		{name: "clear", plan: addition, calls: 2},
		{name: "reservedName", plan: addition, occupied: true, calls: 1, status: 409, code: "unmanaged_table"},
		{name: "duplicate", plan: addition, duplicate: true, calls: 2, status: 422, code: "migration_unique_conflict"},
		{name: "catalogError", plan: addition, failAt: 1, calls: 1},
		{name: "scanError", plan: addition, failAt: 2, calls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			probe := &pgPreflightProbe{query: func(q string, args []driver.NamedValue) (driver.Rows, error) {
				calls++
				value := tc.duplicate
				if calls == 1 {
					if !strings.Contains(q, "pg_catalog.pg_class") || !strings.Contains(q, "n.nspname='public'") ||
						!strings.Contains(q, "r.relname IN ($1,$2,$3)") || len(args) != len(addition.Indexes) {
						t.Fatalf("unexpected name check %q", q)
					}
					for i, index := range addition.Indexes {
						if args[i].Value != tableName(old.ID)+"_ix_"+digest(index.ID)[:20] {
							t.Fatal("unexpected physical index name")
						}
					}
					value = tc.occupied
				} else if len(args) != 1 || args[0].Value != old.TenantID || strings.Contains(q, old.TenantID) ||
					!strings.Contains(q, pgManagedIdent(columnName(quantity))) || !strings.Contains(q, pgManagedIdent(columnName(code))) {
					t.Fatalf("unexpected tenant or index scan %q", q)
				}
				if calls == tc.failAt {
					return nil, failure
				}
				return catalogRows([]string{"exists"}, []driver.Value{value}), nil
			}}
			db := sql.OpenDB(probe)
			defer db.Close()
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			err = preflightPGAddition(t.Context(), tx, old, tc.plan)
			if calls != tc.calls {
				t.Fatalf("got %d queries, want %d", calls, tc.calls)
			}
			var api *apiError
			switch {
			case tc.failAt != 0:
				if !errors.Is(err, failure) {
					t.Fatalf("query error lost: %v", err)
				}
			case tc.code != "":
				if !errors.As(err, &api) || api.status != tc.status || api.code != tc.code {
					t.Fatalf("got %v, want %d %s", err, tc.status, tc.code)
				}
			case err != nil:
				t.Fatal(err)
			}
		})
	}
}
