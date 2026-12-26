package data

import (
	"context"
	"database/sql"
	"sort"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func schemaFamilyLockIDs(m c.SchemaFamilyMigration) []string {
	ids := make([]string, 0, len(m.Members)+len(m.Context))
	for _, member := range m.Members {
		ids = append(ids, member.Definition.ID)
	}
	for _, ancestor := range m.Context {
		ids = append(ids, ancestor.Definition.ID)
	}
	sort.Strings(ids)
	return ids
}

func schemaFamilyContextOperationID(m c.SchemaFamilyMigration, id string) string {
	value := digest([]string{"schema-family-context-v1", m.OperationID, id})[:32]
	return value[:8] + "-" + value[8:12] + "-" + value[12:16] + "-" + value[16:20] + "-" + value[20:]
}

func (h *handler) lockSchemaFamilyGates(ctx context.Context, tx *sql.Tx, m c.SchemaFamilyMigration) error {
	tenant := m.Members[0].Definition.TenantID
	for _, id := range schemaFamilyLockIDs(m) {
		var status string
		if err := tx.QueryRowContext(ctx, h.platformBind("SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=? FOR UPDATE"), tenant, id).Scan(&status); err != nil {
			return err
		}
	}
	return nil
}

func (h *handler) verifyFamilyTable(ctx context.Context, tx *sql.Tx, d c.Definition) error {
	if !h.platformPostgres() {
		return verifyTable(ctx, tx, d)
	}
	spec, err := postgresManagedTable(d)
	if err != nil {
		return err
	}
	return verifyPostgresManagedTable(ctx, tx, spec)
}

// Context ancestors remain readable/writable. Their persistent reservation
// prevents a different structural operation from changing either ancestor
// chain between member preparation, Metadata commit and atomic activation.
func (h *handler) checkSchemaFamilyContext(ctx context.Context, reader *sql.Tx, m c.SchemaFamilyMigration, reserved bool) error {
	for _, ancestor := range m.Context {
		item := c.SchemaFamilyMigrationMember{Previous: ancestor, Definition: ancestor.Definition}
		gate, err := h.readFamilyGate(ctx, reader, item, false)
		if err != nil {
			return err
		}
		if err = checkOldFamilyGate(gate, item); err != nil {
			return problem(409, "schema_family_context_changed", "新旧祖先存储与固定计划不一致")
		}
		if err = h.verifyFamilyTable(ctx, reader, ancestor.Definition); err != nil {
			return problem(422, "physical_schema_changed", "新旧祖先物理结构与固定计划不一致")
		}
		if !reserved {
			if err = rejectPlatformFamilyReservation(ctx, reader, ancestor.Definition.TenantID, ancestor.Definition.ID, h.platformPostgres()); err != nil {
				return err
			}
			continue
		}
		var family, operation string
		if err = reader.QueryRowContext(ctx, h.platformBind("SELECT family_operation_id,member_operation_id FROM af_data_schema_family_members WHERE tenant_id=? AND definition_id=?"), ancestor.Definition.TenantID, ancestor.Definition.ID).Scan(&family, &operation); err != nil || family != m.OperationID || operation != schemaFamilyContextOperationID(m, ancestor.Definition.ID) {
			return problem(409, "schema_family_conflict", "新旧祖先预留与原换父操作不一致")
		}
	}
	return nil
}
