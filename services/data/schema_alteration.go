package data

import (
	"context"
	"database/sql"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type platformMigration struct {
	c.SchemaAddition
	alterStatement string
	refreshETags   bool
	rebound        []c.Index
	requireEmpty   bool
}

func planPlatformMigration(old, next c.Definition) (platformMigration, []string, error) {
	addition, statements, err := platformAdditionPlan(old, next)
	if err == nil {
		return platformMigration{SchemaAddition: addition, refreshETags: len(addition.Properties) > 0}, statements, nil
	}
	alter, alterErr := c.ValidateSchemaAlteration(old, next)
	if alterErr != nil {
		return platformMigration{}, nil, err
	}
	return platformAlterationPlan(next, alter)
}

// Callers must validate the allowed old/target delta before compiling SQL.
// Keeping compilation separate preserves the ordinary single-schema guard.
func platformAlterationPlan(next c.Definition, alter c.SchemaAlteration) (platformMigration, []string, error) {
	if err := validateSchema(next); err != nil {
		return platformMigration{}, nil, err
	}
	table := quote(tableName(next.ID))
	var clauses []string
	for _, idx := range alter.Rebound {
		clauses = append(clauses, "DROP INDEX "+quote(physical("ix_", idx.ID)))
	}
	for _, p := range alter.Dropped {
		clauses = append(clauses, "DROP COLUMN "+quote(columnName(p.ID)))
	}
	for _, p := range alter.Widened {
		clauses = append(clauses, "MODIFY COLUMN "+platformColumn(p, p.Nullable))
	}
	for _, idx := range alter.Rebound {
		clauses = append(clauses, "ADD "+platformIndex(idx))
	}
	plan := platformMigration{alterStatement: "ALTER TABLE " + table + " " + strings.Join(clauses, ", "), refreshETags: len(alter.Dropped)+len(alter.Widened) > 0, rebound: alter.Rebound}
	statements := []string{plan.alterStatement}
	if plan.refreshETags {
		statements = append(statements, "UPDATE "+table+" SET `etag`=UUID() WHERE `tenant_id`=?")
	}
	return plan, statements, nil
}

func (plan platformMigration) preflight(ctx context.Context, db schemaCatalog, old c.Definition) error {
	if plan.requireEmpty {
		if err := checkSchemaAbstractAdmission(ctx, db, old, false); err != nil {
			return err
		}
	}
	addition := plan.SchemaAddition
	if len(plan.rebound) > 0 {
		addition.Indexes = plan.rebound
	}
	return preflightPlatformIndexes(ctx, db, old, addition)
}

func (plan platformMigration) prepareAlteration(ctx context.Context, conn *sql.Conn, old, next c.Definition) error {
	// MySQL commits this ALTER atomically. An ambiguous response may leave
	// the exact target already present, in which case only ETags remain.
	if err := verifyTable(ctx, conn, next); err == nil {
		return nil
	}
	if err := verifyTable(ctx, conn, old); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, plan.alterStatement)
	return err
}
