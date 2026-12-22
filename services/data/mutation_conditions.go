package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func checkMutationNewRow(ctx context.Context, store mutationStore, schema *c.Schema, values map[string]json.RawMessage, dec c.Decision) error {
	filter := dec.NewRowFilter
	if filter == nil {
		filter = dec.RowFilter
	}
	return checkMutationRow(ctx, store, schema, values, filter)
}

func checkMutationRow(ctx context.Context, store mutationStore, schema *c.Schema, values map[string]json.RawMessage, filter *c.Expression) error {
	if filter == nil {
		return nil
	}
	return checkPlatformRow(ctx, store.Tx(), schema, values, filter, postgresMutation(store))
}

func checkPlatformRow(ctx context.Context, tx *sql.Tx, schema *c.Schema, values map[string]json.RawMessage, filter *c.Expression, postgres bool) error {
	if filter == nil {
		return nil
	}
	if !postgres {
		return checkRowFilter(ctx, tx, schema, values, filter)
	}

	compiler := expressionCompiler{schema: schema, allowed: []string{"*"}}
	condition, args, err := compiler.compile(filter, 0)
	if err != nil {
		return err
	}
	// Predicate parameters precede the candidate columns in the SELECT.
	columns := make([]string, 0, len(schema.Properties))
	for _, property := range storedProperties(schema.Properties) {
		raw, ok := values[property.ID]
		if !ok {
			return problem(422, "missing_field", "新行属性不完整")
		}
		value, err := managedFieldValue(property, raw, true)
		if err != nil {
			return err
		}
		cast, err := postgresMutationCast(property)
		if err != nil {
			return err
		}
		columns = append(columns, cast+" AS "+quote(columnName(property.ID)))
		args = append(args, value)
	}
	statement := "SELECT COALESCE((" + condition + "), FALSE) FROM (SELECT " + strings.Join(columns, ",") + ") AS candidate"
	var allowed bool
	if err := tx.QueryRowContext(ctx, managedSQL(statement, true), args...).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return problem(403, "forbidden_row", "数据不满足当前授权行条件")
	}
	return nil
}

// PostgreSQL needs a concrete type even when a bound value is NULL. Match the
// managed column types and collation for both row filters and upsert keys.
func postgresMutationCast(property c.Property) (string, error) {
	switch property.DataType {
	case "string":
		return `CAST(? AS varchar(255)) COLLATE "C"`, nil
	case "uuid":
		return `CAST(? AS varchar(36)) COLLATE "C"`, nil
	case "text", "longtext":
		return `CAST(? AS text) COLLATE "C"`, nil
	case "boolean":
		return "CAST(? AS boolean)", nil
	case "timestamp":
		// typedValue normalizes to UTC and the platform connector requires UTC.
		return "CAST(? AS " + pgManagedTimestamp + ")", nil
	case "int64", "decimal":
		typ, err := sqlType(property)
		if err != nil {
			return "", err
		}
		return "CAST(? AS " + typ + ")", nil
	default:
		return "", problem(422, "unsupported", "PostgreSQL 不支持该属性类型")
	}
}

func mutationEqualPostgres(ctx context.Context, store mutationStore, property c.Property, left, right any) (bool, error) {
	cast, err := postgresMutationCast(property)
	if err != nil {
		return false, err
	}
	statement := "SELECT COALESCE((" + cast + " = " + cast + "), FALSE)"
	var equal bool
	err = store.Tx().QueryRowContext(ctx, managedSQL(statement, true), left, right).Scan(&equal)
	return equal, err
}
