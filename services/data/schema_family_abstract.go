package data

import (
	"context"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// The final caller holds every family gate, draining concurrent writes/import
// registration first. No instance, producer or runtime result is discarded.
func checkSchemaAbstractAdmission(ctx context.Context, db schemaCatalog, old c.Definition, postgres bool) error {
	var inUse bool
	if err := db.QueryRowContext(ctx, managedSQL("SELECT EXISTS(SELECT 1 FROM "+quote(tableName(old.ID))+" WHERE tenant_id=?)", postgres), old.TenantID).Scan(&inUse); err != nil {
		return err
	}
	if inUse {
		return problem(422, "schema_abstract_instances", "模型仍有直接实例，不能转换为抽象模型；不会自动删除或移动记录")
	}
	inPlan := "JSON_CONTAINS(JSON_EXTRACT(mapped_target,'$.chunks'),JSON_OBJECT('schemaId',?))"
	if postgres {
		inPlan = "CASE WHEN " + pgCSVInvalidTarget + " THEN TRUE ELSE " + pgCSVTargetContainsSchema + " END"
	}
	query := `SELECT EXISTS(SELECT 1 FROM af_data_csv_imports
 WHERE tenant_id=? AND (schema_id=? OR ` + inPlan + `)
 AND (mapped_pending<>'' OR (status IN ('queued','failed','paused','pausing') AND expires_at>` + managedNow(postgres) + ")))"
	if err := db.QueryRowContext(ctx, managedSQL(query, postgres), old.TenantID, old.ID, old.ID).Scan(&inUse); err != nil {
		return err
	}
	if inUse {
		return problem(422, "schema_abstract_import", "模型仍有未处理导入，不能转换为抽象模型")
	}
	if err := db.QueryRowContext(ctx, managedSQL(`SELECT EXISTS(SELECT 1 FROM af_data_lifecycle_computations q
 JOIN af_data_outbox o ON o.id=q.id WHERE o.tenant_id=? AND o.schema_id=?
 AND q.status NOT IN ('succeeded','failed','timed_out','canceled','interrupted'))`, postgres), old.TenantID, old.ID).Scan(&inUse); err != nil {
		return err
	}
	if inUse {
		return problem(422, "schema_abstract_computation", "模型仍有未结束的记录计算，不能转换为抽象模型")
	}
	return nil
}
