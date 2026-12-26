package data

import (
	"context"
	"database/sql"
	"errors"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type pgFamilyPlan struct {
	target     pgManagedTable
	statements []string
	args       [][]any
}

// The HTTP handler has already checked the manifest, including both effective
// inheritance trees and the per-member copy instructions.
func pgPlanFamilyMember(ctx context.Context, tx *sql.Tx, kind string, item c.SchemaFamilyMigrationMember, preview bool) (pgFamilyPlan, error) {
	var plan pgFamilyPlan
	old, next := item.Previous.Definition, item.Definition
	spec, err := postgresManagedTable(next)
	if err != nil {
		return plan, err
	}
	if old.Schema.Lifecycle != nil || next.Schema.Lifecycle != nil {
		return plan, problem(422, "unsupported_migration", "PostgreSQL 暂不支持变更带记录流程的模型定义")
	}
	plan.target = spec
	var addition c.SchemaAddition
	var alteration c.SchemaAlteration
	switch kind {
	case "", c.SchemaFamilyCopyV1, c.SchemaFamilyReparentV1:
		switch kind {
		case c.SchemaFamilyCopyV1:
			addition, err = c.ValidateSchemaFamilyCopy(old, next, item.Copies)
		case c.SchemaFamilyReparentV1:
			addition, err = c.ValidateSchemaFamilyReparent(old, next)
		default:
			addition, err = c.ValidateSchemaFamilyAddition(old, next)
		}
		if err == nil {
			addition, plan.statements, plan.args, err = pgAdditionStatements(old, next, addition)
		}
	case c.SchemaFamilyAlterationV1:
		alteration, err = c.ValidateSchemaFamilyAlteration(old, next)
		if err == nil {
			alteration, plan.statements, plan.args, err = pgAlterationStatements(old, next, alteration)
		}
	case c.SchemaFamilyRetirementV1, c.SchemaFamilyRemovalV1:
		alteration, plan.statements, plan.args, err = pgRetirementStatements(old, next)
	case c.SchemaFamilyMetadataV1, c.SchemaFamilyAbstractV1:
		// The shared validation guarantees these changes have no physical effect.
		plan.statements = []string{}
	default:
		return plan, problem(422, "unsupported_family_migration", "不支持该继承族变更")
	}
	if err != nil {
		return plan, err
	}
	if err = preflightPGMigration(ctx, tx, old, addition, alteration, preview); err != nil {
		return plan, err
	}
	if kind == c.SchemaFamilyAbstractV1 && !old.Schema.Abstract && next.Schema.Abstract {
		err = checkSchemaAbstractAdmission(ctx, tx, old, true)
	}
	return plan, err
}

func (h *handler) pgFamilyPreflight(ctx context.Context, tx *sql.Tx, m c.SchemaFamilyMigration, preview bool) ([]pgFamilyPlan, error) {
	if !preview {
		if err := h.lockSchemaFamilyGates(ctx, tx, m); err != nil {
			return nil, err
		}
	}
	if err := h.checkSchemaFamilyContext(ctx, tx, m, false); err != nil {
		return nil, err
	}
	for _, item := range m.Members {
		gate, err := h.readFamilyGate(ctx, tx, item, false)
		if err != nil {
			return nil, err
		}
		if err = checkOldFamilyGate(gate, item); err != nil {
			return nil, err
		}
		if err = rejectPlatformFamilyReservation(ctx, tx, item.Definition.TenantID, item.Definition.ID, true); err != nil {
			return nil, err
		}
	}
	if err := h.checkSchemaFamilyFieldImpact(ctx, tx, m); err != nil {
		return nil, err
	}
	plans := make([]pgFamilyPlan, len(m.Members))
	for i, item := range m.Members {
		plan, err := pgPlanFamilyMember(ctx, tx, m.ChangeKind, item, preview)
		if err != nil {
			return nil, err
		}
		plans[i] = plan
	}
	return plans, nil
}

// Unlike MySQL, PostgreSQL can roll back all member DDL with its gate and
// backfill receipts. No partially prepared member becomes visible.
func (h *handler) postgresSchemaFamily(ctx context.Context, m c.SchemaFamilyMigration, step pgPublicationStep) (c.SchemaFamilyMigrationResult, error) {
	result := familyResult(m, "preview")
	tenant := m.Members[0].Definition.TenantID
	preview := step == pgPreview
	err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if !preview {
			// Serialize first use of the operation ID before reading an absent row.
			if err := pgLockPublication(ctx, tx, "family:"+m.OperationID); err != nil {
				return err
			}
			for _, id := range schemaFamilyLockIDs(m) {
				if err := pgLockPublication(ctx, tx, tableName(id)); err != nil {
					return err
				}
			}
			status, err := h.loadSchemaFamily(ctx, tx, m, true)
			if err == nil {
				if status == "succeeded" {
					result = familyResult(m, "ready")
					return nil
				}
				if status != "prepared" {
					return problem(409, "schema_family_incomplete", "继承族尚未完成全部成员准备")
				}
				if err = h.checkFamilyActivation(ctx, tx, m, step == pgActivate); err != nil {
					return err
				}
				if step == pgPrepare {
					result = familyResult(m, "prepared")
					return nil
				}
				result = familyResult(m, "ready")
				return h.releaseSchemaFamily(ctx, tx, m)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if step == pgActivate {
				return problem(409, "schema_family_conflict", "继承族操作尚未登记")
			}
			result = familyResult(m, "prepared")
		}
		plans, err := h.pgFamilyPreflight(ctx, tx, m, preview)
		if err != nil {
			var detail *apiError
			if !preview && errors.As(err, &detail) && detail.status == 422 {
				return problem(422, "schema_family_rejected", detail.message)
			}
			return err
		}
		for i, plan := range plans {
			result.Members[i].Statements = plan.statements
		}
		if preview {
			return nil
		}
		if err = h.reserveSchemaFamily(ctx, tx, m); err != nil {
			return err
		}
		for i, plan := range plans {
			if err = executePGMigration(ctx, tx, plan.target, plan.statements, plan.args); err != nil {
				return err
			}
			item := m.Members[i]
			if _, err = tx.ExecContext(ctx, "UPDATE af_data_schema_migrations SET status='prepared',backfilled=TRUE WHERE tenant_id=$1 AND operation_id=$2", tenant, item.OperationID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE af_data_gates SET status='prepared' WHERE tenant_id=$1 AND definition_id=$2", tenant, item.Definition.ID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE af_data_schema_families SET status='prepared' WHERE tenant_id=$1 AND operation_id=$2", tenant, m.OperationID)
		return err
	})
	return result, platformWriteError(err)
}
