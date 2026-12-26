package data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLManagedMutationGuards(t *testing.T) {
	requireProblem := func(t *testing.T, err error, status int, code string) {
		t.Helper()
		var api *apiError
		if !errors.As(err, &api) || api.status != status || api.code != code {
			t.Fatalf("expected %d %s, got %T", status, code, err)
		}
	}

	t.Run("managed single table", func(t *testing.T) {
		d := pgDDLTestSchema()
		s := d.Schema
		s.Indexes = []c.Index{{ID: c.NewID(), Unique: true, FieldIDs: []string{s.Properties[0].ID}}}
		s.QualityRules = []c.DataQualityRule{qualityAssertion("数量非负", s.Properties[1].ID, "gte", "0", true)}
		if err := validatePostgresMutation(d); err != nil {
			t.Fatalf("ordinary managed writes should be admitted: %T", err)
		}
	})

	t.Run("managed fulltext", func(t *testing.T) {
		d := pgDDLTestSchema()
		d.Schema.Indexes = []c.Index{{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{d.Schema.Properties[0].ID}}}
		if err := validatePostgresMutation(d); err != nil {
			t.Fatalf("text index blocked writes: %T", err)
		}
	})

	for _, mode := range []string{"schema_2_db", "db_2_schema"} {
		t.Run("external/"+mode, func(t *testing.T) {
			d := pgDDLTestSchema()
			s := d.Schema
			s.Mode = mode
			sourceID := c.NewID()
			s.StorageBinding = &c.StorageBinding{DataSourceID: sourceID, Table: "records", IDColumn: "id"}
			for i, column := range []string{"code", "quantity"} {
				s.Properties[i].Default = nil
				s.Properties[i].Mapping = &c.PropertyMapping{DataSourceID: sourceID, Column: column}
			}
			if err := validateSchema(d); err != nil {
				t.Fatalf("expected a valid mapped schema before platform admission: %T", err)
			}
			requireProblem(t, validatePostgresMutation(d), 422, "mapped_writes_unsupported")
		})
	}
	t.Run("source driver does not select platform behavior", func(t *testing.T) {
		for _, driver := range []string{"mysql", "postgresql"} {
			store := &mappedMutationStore{table: &mappedTable{source: c.DataSource{Driver: driver}}}
			if postgresMutation(store) {
				t.Fatal("mapped store selected managed PostgreSQL semantics")
			}
		}
	})

	for _, tc := range []struct {
		name   string
		change func(*c.Definition)
		code   string
	}{
		{"missing schema", func(d *c.Definition) { d.Schema = nil }, "mapped_writes_unsupported"},
		{"lifecycle", func(d *c.Definition) { d.Schema.Lifecycle = &c.SchemaLifecycle{} }, "unsupported_lifecycle"},
		{"stageApproval", func(d *c.Definition) {
			d.Schema.Lifecycle = lifecycleDeclaration()
			d.Schema.Lifecycle.Stages[1].Approval = &c.LifecycleApproval{}
		}, "invalid_lifecycle_approval"},
		{"stageRouting", func(d *c.Definition) {
			d.Schema.Lifecycle = lifecycleDeclaration()
			d.Schema.Lifecycle.Stages[2].Routing = &c.LifecycleRouting{}
		}, "invalid_lifecycle_routing"},
		{"invalid file on later field", func(d *c.Definition) {
			d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: c.NewID(), Name: "附件", DataType: "longtext", Nullable: false, FileKind: c.FilePropertyAttachmentList})
		}, "invalid_file_property"},
		{"field mapping without binding", func(d *c.Definition) {
			d.Schema.Properties[1].Mapping = &c.PropertyMapping{DataSourceID: c.NewID(), Column: "quantity"}
		}, "unsupported"},
		{"reverse without binding", func(d *c.Definition) { d.Schema.Mode = "db_2_schema" }, "unsupported"},
		{"split layout", func(d *c.Definition) { d.Schema.StorageLayout = "split" }, "unsupported"},
		{"abstract", func(d *c.Definition) { d.Schema.Abstract = true }, "abstract_schema"},
		{"inheritance", func(d *c.Definition) {
			d.Schema.BaseSchemaRef = &c.SchemaReference{ID: c.NewID()}
		}, "invalid_inheritance"},
		{"mixed definitions", func(d *c.Definition) { d.Link = pgDDLTestLink("N:M").Link }, "unsupported"},
		{"fulltext on number", func(d *c.Definition) {
			d.Schema.Indexes = []c.Index{{ID: c.NewID(), Type: "fulltext", FieldIDs: []string{d.Schema.Properties[1].ID}}}
		}, "invalid_fulltext_index"},
		{"stored calculation", func(d *c.Definition) {
			id := d.Schema.Properties[1].ID
			d.Schema.Properties = append(d.Schema.Properties, c.Property{
				ID: c.NewID(), Name: "双倍", DataType: "decimal", Precision: 20, ReadOnly: true, Nullable: true,
				Calculation: &c.Calculation{Strategy: "stored_sync", Expression: c.CalculationExpression{
					Op: "add", Args: []c.CalculationField{{FieldID: id}, {FieldID: id}},
				}},
			})
		}, "unsupported"},
	} {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			d := pgDDLTestSchema()
			tc.change(&d)
			requireProblem(t, validatePostgresMutation(d), 422, tc.code)
		})
	}

	checkRetries := func(t *testing.T, err error, postgres, retryAll, retryUpsert bool) {
		t.Helper()
		for _, op := range []string{"create", "update", "delete", "upsert"} {
			want := retryAll
			if op == "upsert" {
				want = retryUpsert
			}
			if retryMutation(err, op, postgres) != want {
				t.Fatalf("unexpected retry policy for %s", op)
			}
			// In particular, a PostgreSQL source on a MySQL platform must
			// not trigger managed PostgreSQL retries.
			if retryMutation(err, op, !postgres) {
				t.Fatalf("retried a different driver's error for %s", op)
			}
		}
	}

	for _, tc := range []struct {
		state, code           string
		retryAll, retryUpsert bool
	}{
		{"40P01", "transaction_conflict", true, true},
		{"40001", "transaction_conflict", true, true},
		{"23505", "constraint_conflict", false, true},
		{"23503", "link_restrict", false, false},
		{"23514", "", false, false},
		{"55P03", "", false, false},
		{"57014", "", false, false},
		{"08006", "", false, false},
	} {
		t.Run("SQLSTATE/"+tc.state, func(t *testing.T) {
			err := fmt.Errorf("mutation: %w", &pgconn.PgError{Code: tc.state})
			checkRetries(t, err, true, tc.retryAll, tc.retryUpsert)
			got := managedMutationError(err)
			if tc.code != "" {
				requireProblem(t, got, 409, tc.code)
			} else if got != err {
				t.Fatal("unmapped SQLSTATE should preserve the original error")
			}
		})
	}

	for _, tc := range []struct {
		number                uint16
		code                  string
		retryAll, retryUpsert bool
	}{
		{1213, "transaction_conflict", true, true},
		{1205, "transaction_conflict", true, true},
		{1062, "constraint_conflict", false, true},
		{1451, "link_restrict", false, false},
		{1452, "link_endpoint_conflict", false, false},
	} {
		t.Run(fmt.Sprintf("MySQL/%d", tc.number), func(t *testing.T) {
			err := fmt.Errorf("mutation: %w", &mysql.MySQLError{Number: tc.number})
			checkRetries(t, err, false, tc.retryAll, tc.retryUpsert)
			if managedMutationError(err) != err {
				t.Fatal("MySQL errors must reach the existing HTTP error handler unchanged")
			}
			w := httptest.NewRecorder()
			writeError(w, err)
			var body c.Error
			if w.Code != 409 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Code != tc.code {
				t.Fatal("unexpected MySQL conflict response")
			}
		})
	}

	t.Run("non-driver errors", func(t *testing.T) {
		for _, err := range []error{context.Canceled, context.DeadlineExceeded, errors.New("SQLSTATE 40001"), problem(409, "transaction_conflict", "")} {
			if retryMutation(err, "upsert", true) || retryMutation(err, "upsert", false) || managedMutationError(err) != err {
				t.Fatal("non-driver failure was retried or remapped")
			}
		}
	})
}
