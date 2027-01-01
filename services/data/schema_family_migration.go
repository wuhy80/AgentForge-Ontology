package data

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Metadata hydrates enum options on GET. The manifest binds the stored schema,
// including EnumID, but excludes those response-only values and revisions.
func familyDefinitionDigest(d c.Definition) string {
	if d.Schema != nil {
		s := *d.Schema
		s.Properties = slices.Clone(s.Properties)
		for i := range s.Properties {
			if s.Properties[i].EnumID != "" {
				s.Properties[i].EnumValues, s.Properties[i].EnumETag = nil, ""
			}
		}
		d.Schema = &s
	}
	return digest(d)
}

// Reservation checks run after taking the member's gate lock. Consequently a
// normal publication cannot race the atomic reservation-and-closure transaction.
func rejectFamilyReservation(ctx context.Context, reader relocationGateReader, tenant, id string) error {
	return rejectPlatformFamilyReservation(ctx, reader, tenant, id, false)
}

func rejectPlatformFamilyReservation(ctx context.Context, reader relocationGateReader, tenant, id string, postgres bool) error {
	var operation string
	const reservation = "SELECT family_operation_id FROM af_data_schema_family_members WHERE tenant_id=? AND definition_id=?"
	err := reader.QueryRowContext(ctx, managedSQL(reservation, postgres), tenant, id).Scan(&operation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return problem(409, "schema_family_reserved", "模型属于尚未完成的继承族迁移，请恢复整个继承族")
}

func orderedFamily(m c.SchemaFamilyMigration) c.SchemaFamilyMigration {
	m.Members = append([]c.SchemaFamilyMigrationMember(nil), m.Members...)
	sort.Slice(m.Members, func(i, j int) bool { return m.Members[i].Definition.ID < m.Members[j].Definition.ID })
	return m
}

func familyPrepareRequest(member c.SchemaFamilyMigrationMember) c.PrepareRequest {
	return c.PrepareRequest{OperationID: member.OperationID, PreviousDigest: member.Previous.ETag, Definition: member.Definition, Digest: member.Digest}
}

func familyResult(m c.SchemaFamilyMigration, status string) c.SchemaFamilyMigrationResult {
	result := c.SchemaFamilyMigrationResult{OperationID: m.OperationID, Status: status, Members: make([]c.SchemaFamilyMemberResult, 0, len(m.Members))}
	for _, item := range m.Members {
		result.Members = append(result.Members, c.SchemaFamilyMemberResult{DefinitionID: item.Definition.ID, Name: item.Definition.Name, PreviousETag: item.Previous.ETag, ETag: item.Digest, Status: status, Statements: []string{}})
	}
	return result
}

func (h *handler) schemaFamilyHTTP(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenant, err := h.internalTenant(r)
		if err != nil {
			writeError(w, err)
			return
		}
		var manifest c.SchemaFamilyMigration
		if err = decode(w, r, &manifest); err != nil {
			writeError(w, err)
			return
		}
		if err = c.ValidateSchemaFamilyMigration(manifest); err != nil {
			writeError(w, problem(422, "invalid_schema_family", err.Error()))
			return
		}
		if manifest.Members[0].Definition.TenantID != tenant {
			writeError(w, problem(422, "invalid_schema_family", "继承族与请求租户不匹配"))
			return
		}
		manifest = orderedFamily(manifest)
		if h.cfg.Engine == nil {
			writeError(w, problem(503, "storage_unavailable", "存储未配置"))
			return
		}
		var result c.SchemaFamilyMigrationResult
		switch action {
		case "preview":
			result, err = h.previewSchemaFamily(r.Context(), manifest)
		case "prepare":
			result, err = h.prepareSchemaFamily(r.Context(), manifest)
		case "activate":
			result, err = h.activateSchemaFamily(r.Context(), manifest)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, result)
	}
}

func (h *handler) validateFamilyBackend(ctx context.Context, manifest c.SchemaFamilyMigration) error {
	if err := h.checkBackend(ctx); err != nil {
		return err
	}
	for _, item := range manifest.Members {
		if _, err := ddl(item.Definition); err != nil {
			return err
		}
		if _, _, err := schemaFamilyPlanner(manifest.ChangeKind, item.Copies)(item.Previous.Definition, item.Definition); err != nil {
			return err
		}
		if err := checkFulltextBackend(ctx, h.cfg.Engine.DB(), item.Definition.Schema); err != nil {
			return err
		}
	}
	return nil
}

func (h *handler) loadSchemaFamily(ctx context.Context, reader relocationGateReader, m c.SchemaFamilyMigration, lock bool) (string, error) {
	query := "SELECT manifest_digest,manifest_json,status FROM af_data_schema_families WHERE tenant_id=? AND operation_id=?"
	if lock {
		query += " FOR UPDATE"
	}
	var signature, raw, status string
	err := reader.QueryRowContext(ctx, h.platformBind(query), m.Members[0].Definition.TenantID, m.OperationID).Scan(&signature, &raw, &status)
	if err != nil {
		return "", err
	}
	var saved c.SchemaFamilyMigration
	if json.Unmarshal([]byte(raw), &saved) != nil || c.ValidateSchemaFamilyMigration(saved) != nil || signature != m.ManifestDigest || saved.OperationID != m.OperationID || saved.ManifestDigest != signature {
		return "", problem(409, "schema_family_conflict", "继承族清单与已登记操作不一致")
	}
	if status != "preparing" && status != "prepared" && status != "succeeded" {
		return "", problem(409, "schema_family_conflict", "继承族操作状态无法核对")
	}
	return status, nil
}

type familyGate struct {
	operation, digest, previous, status, raw, signature string
}

func (h *handler) readFamilyGate(ctx context.Context, reader relocationGateReader, item c.SchemaFamilyMigrationMember, lock bool) (familyGate, error) {
	query := "SELECT operation_id,digest,previous_digest,status,definition,storage_signature FROM af_data_gates WHERE tenant_id=? AND definition_id=?"
	if lock {
		query += " FOR UPDATE"
	}
	var gate familyGate
	err := reader.QueryRowContext(ctx, h.platformBind(query), item.Definition.TenantID, item.Definition.ID).Scan(&gate.operation, &gate.digest, &gate.previous, &gate.status, &gate.raw, &gate.signature)
	return gate, err
}

func checkOldFamilyGate(gate familyGate, item c.SchemaFamilyMigrationMember) error {
	var old c.Definition
	if gate.status != "ready" || gate.digest != item.Previous.ETag || json.Unmarshal([]byte(gate.raw), &old) != nil || digest(old) != item.Previous.ETag || gate.signature != storageSignature(item.Previous.Definition) {
		return problem(409, "schema_family_conflict", "继承族成员存储已改变或未就绪")
	}
	return nil
}

func (h *handler) checkPreparedFamilyGate(ctx context.Context, reader relocationGateReader, m c.SchemaFamilyMigration, item c.SchemaFamilyMigrationMember, gate familyGate) error {
	if gate.operation != item.OperationID || gate.digest != item.Digest || gate.previous != item.Previous.ETag || gate.signature != storageSignature(item.Definition) || gate.status != "preparing" && gate.status != "prepared" {
		return problem(409, "schema_family_conflict", "继承族成员不属于当前迁移操作")
	}
	var definition c.Definition
	if json.Unmarshal([]byte(gate.raw), &definition) != nil || digest(definition) != item.Digest {
		return problem(409, "schema_family_conflict", "继承族成员定义快照无法核对")
	}
	var family, operation string
	if err := reader.QueryRowContext(ctx, h.platformBind("SELECT family_operation_id,member_operation_id FROM af_data_schema_family_members WHERE tenant_id=? AND definition_id=?"), item.Definition.TenantID, item.Definition.ID).Scan(&family, &operation); err != nil {
		return err
	}
	if family != m.OperationID || operation != item.OperationID {
		return problem(409, "schema_family_conflict", "继承族成员预留不匹配")
	}
	return nil
}

func (h *handler) previewSchemaFamily(ctx context.Context, m c.SchemaFamilyMigration) (c.SchemaFamilyMigrationResult, error) {
	if h.platformPostgres() {
		return h.postgresSchemaFamily(ctx, m, pgPreview)
	}
	result := familyResult(m, "preview")
	if err := h.validateFamilyBackend(ctx, m); err != nil {
		return result, err
	}
	tx, err := h.cfg.Engine.DB().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	if err = h.checkSchemaFamilyContext(ctx, tx, m, false); err != nil {
		return result, err
	}
	if err = h.checkSchemaFamilyFieldImpact(ctx, tx, m); err != nil {
		return result, err
	}
	for i, item := range m.Members {
		gate, err := h.readFamilyGate(ctx, tx, item, false)
		if err != nil {
			return result, err
		}
		if err = checkOldFamilyGate(gate, item); err != nil {
			return result, err
		}
		if err = rejectFamilyReservation(ctx, tx, item.Definition.TenantID, item.Definition.ID); err != nil {
			return result, err
		}
		plan, statements, err := schemaFamilyPlanner(m.ChangeKind, item.Copies)(item.Previous.Definition, item.Definition)
		if err != nil {
			return result, err
		}
		if err = verifyTable(ctx, tx, item.Previous.Definition); err != nil {
			return result, problem(422, "physical_schema_changed", "继承族成员的物理结构与当前定义不符")
		}
		if err = plan.preflight(ctx, tx, item.Previous.Definition); err != nil {
			return result, err
		}
		result.Members[i].Statements = statements
	}
	return result, tx.Commit()
}

// Acquire the SAME locks as single-model migrations and index rebuilds. A
// family-only lock would leave old executors free to mutate closed members.
func lockSchemaFamily(ctx context.Context, conn *sql.Conn, m c.SchemaFamilyMigration) (func(), error) {
	var database string
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
		return nil, err
	}
	locks := []string{}
	release := func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for i := len(locks) - 1; i >= 0; i-- {
			var released sql.NullInt64
			if err := conn.QueryRowContext(cleanup, "SELECT RELEASE_LOCK(?)", locks[i]).Scan(&released); err != nil || !released.Valid || released.Int64 != 1 {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				return
			}
		}
	}
	for _, id := range schemaFamilyLockIDs(m) {
		name := "af_schema_" + digest([]string{database, m.Members[0].Definition.TenantID, id})[:48]
		var acquired sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?,0)", name).Scan(&acquired); err != nil || !acquired.Valid || acquired.Int64 != 1 {
			// An ambiguous GET_LOCK may have succeeded; never pool that session.
			if err != nil || !acquired.Valid {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			} else {
				release()
			}
			return nil, problem(409, "schema_family_busy", "继承族成员仍有结构操作正在执行，请稍后重试")
		}
		locks = append(locks, name)
	}
	return release, nil
}

func (h *handler) prepareSchemaFamily(ctx context.Context, m c.SchemaFamilyMigration) (c.SchemaFamilyMigrationResult, error) {
	if h.platformPostgres() {
		return h.postgresSchemaFamily(ctx, m, pgPrepare)
	}
	result := familyResult(m, "prepared")
	status, err := h.loadSchemaFamily(ctx, h.cfg.Engine.DB(), m, false)
	if err == nil && status == "succeeded" {
		return familyResult(m, "ready"), nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	if err = h.validateFamilyBackend(ctx, m); err != nil {
		return result, err
	}
	conn, err := h.cfg.Engine.DB().Conn(ctx)
	if err != nil {
		return result, err
	}
	defer conn.Close()
	release, err := lockSchemaFamily(ctx, conn, m)
	if err != nil {
		return result, err
	}
	defer release()
	status, err = h.closeSchemaFamily(ctx, conn, m)
	if err != nil {
		return result, err
	}
	if status == "succeeded" {
		return familyResult(m, "ready"), nil
	}
	for _, item := range m.Members {
		if hasFulltext(item.Definition.Schema) {
			restore, err := fulltextSession(ctx, conn)
			if err != nil {
				return result, problem(503, "schema_family_incomplete", "继承族迁移未完成，请使用原清单恢复")
			}
			defer restore()
			break
		}
	}
	for i, item := range m.Members {
		statements, err := h.applyPlatformMigrationOnConn(ctx, conn, familyPrepareRequest(item), schemaFamilyPlanner(m.ChangeKind, item.Copies))
		if err != nil {
			return result, problem(503, "schema_family_incomplete", "继承族迁移未完成，全部成员保持暂停；请使用原清单恢复")
		}
		result.Members[i].Statements = statements
	}
	if _, err = conn.ExecContext(ctx, "UPDATE af_data_schema_families SET status='prepared' WHERE tenant_id=? AND operation_id=? AND manifest_digest=? AND status IN ('preparing','prepared')", m.Members[0].Definition.TenantID, m.OperationID, m.ManifestDigest); err != nil {
		return result, problem(503, "schema_family_incomplete", "继承族准备回执未完成，请使用原清单恢复")
	}
	return result, nil
}

func (h *handler) closeSchemaFamily(ctx context.Context, conn *sql.Conn, m c.SchemaFamilyMigration) (string, error) {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	status, err := h.loadSchemaFamily(ctx, tx, m, true)
	newFamily := errors.Is(err, sql.ErrNoRows)
	if err != nil && !newFamily {
		return "", err
	}
	if status == "succeeded" {
		return status, nil
	}
	if err = h.lockSchemaFamilyGates(ctx, tx, m); err != nil {
		return "", err
	}
	if err = h.checkSchemaFamilyContext(ctx, tx, m, !newFamily); err != nil {
		return "", err
	}
	for _, item := range m.Members {
		gate, err := h.readFamilyGate(ctx, tx, item, true)
		if err != nil {
			return "", err
		}
		if !newFamily {
			if err = h.checkPreparedFamilyGate(ctx, tx, m, item, gate); err != nil {
				return "", err
			}
			continue
		}
		if err = checkOldFamilyGate(gate, item); err != nil {
			return "", err
		}
		if err = rejectFamilyReservation(ctx, tx, item.Definition.TenantID, item.Definition.ID); err != nil {
			return "", err
		}
	}
	if !newFamily {
		return status, tx.Commit()
	}
	if err = h.checkSchemaFamilyFieldImpact(ctx, tx, m); err != nil {
		var detail *apiError
		if errors.As(err, &detail) && detail.status == 422 {
			return "", problem(422, "schema_family_rejected", detail.message)
		}
		return "", err
	}
	// No DDL or durable gate change has occurred. Only this explicitly named
	// rejection is safe for the coordinator to release its publication guard.
	for _, item := range m.Members {
		plan, _, err := schemaFamilyPlanner(m.ChangeKind, item.Copies)(item.Previous.Definition, item.Definition)
		if err != nil {
			return "", problem(422, "schema_family_rejected", err.Error())
		}
		if err = verifyTable(ctx, tx, item.Previous.Definition); err != nil {
			return "", problem(422, "schema_family_rejected", "继承族物理结构与原定义不符，未开始迁移")
		}
		if err = plan.preflight(ctx, tx, item.Previous.Definition); err != nil {
			var detail *apiError
			if errors.As(err, &detail) && detail.status == 422 {
				return "", problem(422, "schema_family_rejected", detail.message)
			}
			return "", err
		}
	}
	if err = h.reserveSchemaFamily(ctx, tx, m); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		// A commit error may mean the entire closure committed. Never report a
		// safe rejection for this ambiguous boundary.
		return "", problem(503, "schema_family_incomplete", "继承族暂停回执不明，请使用原清单恢复")
	}
	return "preparing", nil
}

// Final admission calls this only after every family gate has been locked.
// Saved-query/CSV writers acquire those same gates before introducing references.
func (h *handler) checkSchemaFamilyFieldImpact(ctx context.Context, db fieldImpactReader, m c.SchemaFamilyMigration) error {
	if m.ChangeKind != c.SchemaFamilyAlterationV1 && m.ChangeKind != c.SchemaFamilyRetirementV1 && m.ChangeKind != c.SchemaFamilyRemovalV1 {
		return nil
	}
	budget := newFieldImpactBudget()
	budget.strict = true
	for _, item := range m.Members {
		impact, err := scanFieldImpact(ctx, db, item.Previous.Definition, item.Definition, budget, h.platformPostgres())
		if err != nil {
			var detail *apiError
			if errors.As(err, &detail) && detail.code == "saved_query_corrupt" {
				return problem(422, "schema_family_impact_unavailable", "保存查询无法读取，不能确认继承族字段影响")
			}
			return err
		}
		for _, field := range impact {
			if blocksFieldChange(field) {
				return problem(422, "schema_family_field_in_use", "继承族字段仍有查询、计算、阶段或导入引用，或影响检查未完成")
			}
		}
	}
	return nil
}

func familyMemberOperations(m c.SchemaFamilyMigration) []string {
	operations := make([]string, 0, len(m.Members))
	for _, item := range m.Members {
		operations = append(operations, item.OperationID)
	}
	return operations
}

func (h *handler) activateSchemaFamily(ctx context.Context, m c.SchemaFamilyMigration) (c.SchemaFamilyMigrationResult, error) {
	if h.platformPostgres() {
		return h.postgresSchemaFamily(ctx, m, pgActivate)
	}
	result := familyResult(m, "ready")
	conn, err := h.cfg.Engine.DB().Conn(ctx)
	if err != nil {
		return result, err
	}
	defer conn.Close()
	release, err := lockSchemaFamily(ctx, conn, m)
	if err != nil {
		return result, err
	}
	defer release()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	status, err := h.loadSchemaFamily(ctx, tx, m, true)
	if err != nil {
		return result, err
	}
	if status == "succeeded" {
		return result, nil
	}
	if status != "prepared" {
		return result, problem(409, "schema_family_incomplete", "继承族尚未完成全部成员准备")
	}
	if err = h.checkFamilyActivation(ctx, tx, m, true); err != nil {
		return result, err
	}
	if err = h.releaseSchemaFamily(ctx, tx, m); err != nil {
		return result, err
	}
	if err = tx.Commit(); err != nil {
		return result, problem(503, "schema_family_incomplete", "继承族激活回执不明，请使用原清单恢复")
	}
	return result, nil
}

// A prepared retry verifies the physical tables and reservations before
// Metadata has switched. Activation also requires the new current definitions.
func (h *handler) checkFamilyActivation(ctx context.Context, tx *sql.Tx, m c.SchemaFamilyMigration, activate bool) error {
	if err := h.lockSchemaFamilyGates(ctx, tx, m); err != nil {
		return err
	}
	if err := h.checkSchemaFamilyContext(ctx, tx, m, true); err != nil {
		return err
	}
	if activate {
		for _, ancestor := range m.Context {
			current, err := h.current(ctx, ancestor.Definition.TenantID, ancestor.Definition.ID)
			if err != nil || current.Status != "active" || current.ETag != ancestor.ETag || familyDefinitionDigest(current.Definition) != ancestor.ETag {
				return problem(409, "schema_family_context_changed", "新旧祖先权威定义与原计划不一致")
			}
		}
	}
	for _, item := range m.Members {
		gate, err := h.readFamilyGate(ctx, tx, item, true)
		if err != nil {
			return err
		}
		if err = h.checkPreparedFamilyGate(ctx, tx, m, item, gate); err != nil {
			return err
		}
		var migrationStatus string
		var backfilled bool
		if err = tx.QueryRowContext(ctx, h.platformBind("SELECT status,backfilled FROM af_data_schema_migrations WHERE tenant_id=? AND operation_id=? AND definition_id=? AND target_digest=?"), item.Definition.TenantID, item.OperationID, item.Definition.ID, item.Digest).Scan(&migrationStatus, &backfilled); err != nil {
			return err
		}
		if gate.status != "prepared" || migrationStatus != "prepared" || !backfilled {
			return problem(409, "schema_family_incomplete", "继承族成员尚未完成准备")
		}
		if err = h.verifyFamilyTable(ctx, tx, item.Definition); err != nil {
			return problem(409, "schema_family_incomplete", "继承族成员物理结构未通过验证")
		}
		if !activate {
			continue
		}
		current, err := h.current(ctx, item.Definition.TenantID, item.Definition.ID)
		if err != nil {
			return fmt.Errorf("verify family activation current: %w", err)
		}
		if current.Status != "active" || current.ETag != item.Digest || familyDefinitionDigest(current.Definition) != item.Digest {
			return problem(409, "schema_family_conflict", "继承族权威定义尚未完整切换")
		}
	}
	return nil
}

func (h *handler) releaseSchemaFamily(ctx context.Context, tx *sql.Tx, m c.SchemaFamilyMigration) error {
	tenant := m.Members[0].Definition.TenantID
	for _, item := range m.Members {
		if _, err := tx.ExecContext(ctx, h.platformBind("UPDATE af_data_gates SET status='ready' WHERE tenant_id=? AND definition_id=? AND operation_id=? AND digest=? AND status='prepared'"), tenant, item.Definition.ID, item.OperationID, item.Digest); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, h.platformBind("UPDATE af_data_schema_families SET status='succeeded' WHERE tenant_id=? AND operation_id=? AND manifest_digest=?"), tenant, m.OperationID, m.ManifestDigest); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, h.platformBind("DELETE FROM af_data_schema_family_members WHERE tenant_id=? AND family_operation_id=?"), tenant, m.OperationID); err != nil {
		return err
	}
	return nil
}

func (h *handler) reserveSchemaFamily(ctx context.Context, tx *sql.Tx, m c.SchemaFamilyMigration) error {
	tenant := m.Members[0].Definition.TenantID
	for _, operation := range append([]string{m.OperationID}, familyMemberOperations(m)...) {
		var count int
		if err := tx.QueryRowContext(ctx, h.platformBind(`SELECT
 (SELECT COUNT(*) FROM af_data_gates WHERE tenant_id=? AND operation_id=?) +
 (SELECT COUNT(*) FROM af_data_schema_migrations WHERE tenant_id=? AND operation_id=?) +
 (SELECT COUNT(*) FROM af_data_schema_families WHERE tenant_id=? AND operation_id=?)`), tenant, operation, tenant, operation, tenant, operation).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return problem(409, "schema_family_conflict", "继承族操作标识已被使用")
		}
	}
	raw, _ := json.Marshal(m)
	if _, err := tx.ExecContext(ctx, h.platformBind("INSERT INTO af_data_schema_families (tenant_id,operation_id,root_id,manifest_digest,manifest_json,status) VALUES (?,?,?,?,?,'preparing')"), tenant, m.OperationID, m.RootID, m.ManifestDigest, string(raw)); err != nil {
		return err
	}
	for _, item := range m.Members {
		previous, _ := json.Marshal(item.Previous.Definition)
		definition, _ := json.Marshal(item.Definition)
		if _, err := tx.ExecContext(ctx, h.platformBind("INSERT INTO af_data_schema_family_members (tenant_id,definition_id,family_operation_id,member_operation_id) VALUES (?,?,?,?)"), tenant, item.Definition.ID, m.OperationID, item.OperationID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, h.platformBind("INSERT INTO af_data_schema_migrations (tenant_id,operation_id,definition_id,previous_definition,target_digest,backfilled,status) VALUES (?,?,?,?,?,FALSE,'preparing')"), tenant, item.OperationID, item.Definition.ID, string(previous), item.Digest); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, h.platformBind("UPDATE af_data_gates SET digest=?,previous_digest=?,operation_id=?,status='preparing',definition=?,storage_signature=? WHERE tenant_id=? AND definition_id=?"), item.Digest, item.Previous.ETag, item.OperationID, string(definition), storageSignature(item.Definition), tenant, item.Definition.ID); err != nil {
			return err
		}
	}
	for _, ancestor := range m.Context {
		if _, err := tx.ExecContext(ctx, h.platformBind("INSERT INTO af_data_schema_family_members (tenant_id,definition_id,family_operation_id,member_operation_id) VALUES (?,?,?,?)"), tenant, ancestor.Definition.ID, m.OperationID, schemaFamilyContextOperationID(m, ancestor.Definition.ID)); err != nil {
			return err
		}
	}
	return nil
}
