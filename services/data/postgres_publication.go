package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) postgresPublicationTarget(d c.Definition) bool {
	return h.cfg.Engine != nil && h.cfg.Engine.Capabilities().Driver == "postgresql" &&
		(d.Kind == c.KindSchema && (d.Schema == nil || d.Schema.StorageBinding == nil) ||
			d.Kind == c.KindLink && d.Link != nil && d.Link.StorageBinding != nil)
}

type pgPublicationStep int

const (
	pgPreview pgPublicationStep = iota
	pgPrepare
	pgActivate
)

type pgPublicationGate struct {
	operation, status, current, previous, signature, raw string
}

func pgPublicationConflict() error {
	return problem(409, "publication_conflict", "请核对发布操作、当前定义及原定义摘要")
}

func pgPublicationSignature(d c.Definition) string {
	if d.Kind == c.KindLink {
		return linkStorageSignature(d)
	}
	return storageSignature(d)
}

// A new operation may advance only a ready Schema. Activation and retries
// must match the original operation, even if they would produce the same DDL.
func (g pgPublicationGate) checkRequest(req c.PrepareRequest, signature string, step pgPublicationStep) (bool, error) {
	if step == pgPreview || step == pgPrepare && req.OperationID != g.operation {
		if g.status != "ready" {
			return false, problem(409, "publication_busy", "存在尚未完成的发布，请使用原操作重试")
		}
		if (step == pgPrepare || req.PreviousDigest != "") && req.PreviousDigest != g.current {
			return false, pgPublicationConflict()
		}
		if step == pgPreview && digest(req.Definition) == g.current && signature == g.signature {
			return false, nil
		}
		if req.Definition.Kind != c.KindSchema {
			return false, problem(422, "unsupported_migration", "PostgreSQL 托管关系仅支持首次发布及原操作重试")
		}
		return true, nil
	}
	if step != pgPrepare && step != pgActivate || req.OperationID != g.operation ||
		step == pgPrepare && g.previous != req.PreviousDigest ||
		req.Digest != g.current || signature != g.signature || (g.status != "prepared" && g.status != "ready") {
		return false, pgPublicationConflict()
	}
	return false, nil
}

// A missing gate does not lock a gap under READ COMMITTED. Serialize the
// physical name before checking for an existing relation, including first
// publication of the same stable ID by another tenant.
func pgLockPublication(ctx context.Context, tx *sql.Tx, name string) error {
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "af_data:"+name)
	return err
}

// A managed edge must refer to ready gates of the same tenant, including
// its optional context. Use the normal endpoint lock order and re-read
// Metadata while each gate is held. No external source is opened.
func (h *handler) pgPublicationEndpoints(ctx context.Context, tx *sql.Tx, d c.Definition) error {
	plan, err := h.logicalLinkPlan(ctx, d)
	if err != nil {
		return err
	}
	if err = h.linkGates(ctx, tx, c.Principal{TenantID: d.TenantID}, plan, nil); err != nil {
		return err
	}
	endpoints := []c.CurrentDefinition{plan.source, plan.target}
	if plan.contextModel != nil {
		if plan.contextModel.Definition.ID != d.Link.ContextSchemaID {
			return pgPublicationConflict()
		}
		endpoints = append(endpoints, *plan.contextModel)
	}
	seen := map[string]bool{}
	for _, cur := range endpoints {
		if cur.Definition.Kind != c.KindSchema || cur.Definition.ID == d.ID {
			return pgPublicationConflict()
		}
		if seen[cur.Definition.ID] {
			continue
		}
		seen[cur.Definition.ID] = true
		spec, err := postgresManagedTable(cur.Definition)
		if err != nil {
			return err
		}
		if err = verifyPostgresManagedTable(ctx, tx, spec); err != nil {
			return err
		}
	}
	return nil
}

// PostgreSQL commits the DDL, indexes, verification and the prepared gate
// together. A retry must never adopt a pre-existing table or move an
// activated gate back to prepared.
func (h *handler) postgresPublication(ctx context.Context, req c.PrepareRequest, step pgPublicationStep) (c.PrepareResult, error) {
	result := c.PrepareResult{OperationID: req.OperationID, Status: "preview", Statements: []string{}}
	d := req.Definition
	if d.Kind == c.KindLink && d.Link != nil && d.Link.StorageBinding != nil {
		switch d.Link.StorageBinding.Mode {
		case "junction", "foreign_key":
			return h.postgresMappedLinkPublication(ctx, req, step)
		}
	}
	spec, err := postgresManagedTable(d)
	if err != nil {
		return result, err
	}
	signature := pgPublicationSignature(d)
	preview := step == pgPreview
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if d.Schema != nil && hasFulltext(d.Schema) {
			if err := verifyPostgresBigramFunction(ctx, tx); err != nil {
				return err
			}
		}
		if d.Kind == c.KindLink {
			if err := h.pgPublicationEndpoints(ctx, tx, d); err != nil {
				return err
			}
		}
		lookup := "SELECT operation_id,status,digest,previous_digest,storage_signature,definition FROM af_data_gates WHERE tenant_id=$1 AND definition_id=$2"
		if !preview {
			if err := pgLockPublication(ctx, tx, spec.name); err != nil {
				return err
			}
			lookup += " FOR UPDATE"
		}
		var g pgPublicationGate
		err := tx.QueryRowContext(ctx, lookup, d.TenantID, d.ID).Scan(&g.operation, &g.status, &g.current, &g.previous, &g.signature, &g.raw)
		missing := errors.Is(err, sql.ErrNoRows)
		if err != nil && !missing {
			return err
		}
		if err := rejectPlatformFamilyReservation(ctx, tx, d.TenantID, d.ID, true); err != nil {
			return err
		}
		if d.Schema != nil && d.Schema.BaseSchemaRef != nil && (missing || g.status == "prepared") {
			if err := pgVerifyBase(ctx, tx, d); err != nil {
				return err
			}
		}
		if missing {
			if step == pgActivate || req.PreviousDigest != "" {
				return pgPublicationConflict()
			}
			if d.Schema != nil {
				if err := validatePostgresLifecycle(d.Schema); err != nil {
					return err
				}
				if err := c.ValidateSchemaCopies(d.Schema, true); err != nil {
					return problem(422, "invalid_schema_backfill", err.Error())
				}
			}
			return pgCreateManaged(ctx, tx, req, spec, signature, preview, &result)
		}
		upgrade, err := g.checkRequest(req, signature, step)
		if err != nil {
			return err
		}
		var stored c.Definition
		if json.Unmarshal([]byte(g.raw), &stored) != nil || stored.ID != d.ID || stored.TenantID != d.TenantID || stored.Kind != d.Kind || digest(stored) != g.current {
			return problem(500, "mapping_corrupt", "无法核对已保存的发布定义")
		}
		if upgrade {
			if stored.Schema == nil || pgPublicationSignature(stored) != g.signature {
				return problem(500, "mapping_corrupt", "无法核对原模型的存储签名")
			}
			return pgPrepareMigration(ctx, tx, stored, req, spec, signature, preview, &result)
		}
		if err := verifyPostgresManagedTable(ctx, tx, spec); err != nil {
			return err
		}
		if d.Kind == c.KindLink && d.Link.Composition {
			if !preview && !d.Link.RequiredOwner {
				if err := lockPlatformComposition(ctx, tx, d.TenantID, true); err != nil {
					return err
				}
			}
			if err := validatePlatformOwnerChange(ctx, tx, d, false, preview, true); err != nil {
				return err
			}
			if err := verifyPlatformComposition(ctx, tx, d, !preview, true); err != nil {
				return err
			}
		}
		if preview {
			return nil
		}
		result.Status = g.status
		if step == pgActivate && g.status == "prepared" {
			_, err = tx.ExecContext(ctx, "UPDATE af_data_gates SET status='ready' WHERE tenant_id=$1 AND definition_id=$2", d.TenantID, d.ID)
			if err != nil {
				return err
			}
			result.Status = "ready"
		}
		return nil
	})
	return result, platformWriteError(err)
}

// Compare the effective child with the same-tenant base while its gate
// is held. A child cannot drop an inherited field or publish against a
// paused or replaced base between preparation and activation.
func pgVerifyBase(ctx context.Context, tx *sql.Tx, child c.Definition) error {
	id := child.Schema.BaseSchemaRef.ID
	var body, etag, signature string
	err := tx.QueryRowContext(ctx, "SELECT definition,digest,storage_signature FROM af_data_gates WHERE tenant_id=$1 AND definition_id=$2 AND status='ready' FOR SHARE", child.TenantID, id).Scan(&body, &etag, &signature)
	if errors.Is(err, sql.ErrNoRows) {
		return problem(409, "schema_family_context_changed", "基类不存在或尚未就绪")
	}
	if err != nil {
		return err
	}
	if err := rejectPlatformFamilyReservation(ctx, tx, child.TenantID, id, true); err != nil {
		return err
	}
	var parent c.Definition
	if json.Unmarshal([]byte(body), &parent) != nil || parent.Schema == nil || digest(parent) != etag || storageSignature(parent) != signature {
		return problem(500, "mapping_corrupt", "无法核对基类的存储定义")
	}
	compiled, err := c.CompileSchemaInheritance(child, &parent)
	if err != nil || digest(compiled) != digest(child) {
		return problem(422, "invalid_inheritance", "子类定义与当前基类的有效声明不一致")
	}
	spec, err := postgresManagedTable(parent)
	if err != nil {
		return err
	}
	return verifyPostgresManagedTable(ctx, tx, spec)
}

func pgPrepareMigration(ctx context.Context, tx *sql.Tx, old c.Definition, req c.PrepareRequest, spec pgManagedTable, signature string, preview bool, result *c.PrepareResult) error {
	d := req.Definition
	// Local fields may change independently. Neither the ancestry nor an
	// inherited declaration may be modified by a single-table operation.
	if !c.SameSchemaInheritance(old.Schema, d.Schema) {
		return problem(422, "unsupported_migration", "继承声明变更须通过继承族迁移")
	}
	if d.Schema.BaseSchemaRef != nil {
		if err := pgVerifyBase(ctx, tx, d); err != nil {
			return err
		}
	}
	if d.Schema.Lifecycle != nil || old.Schema.Lifecycle != nil {
		return problem(422, "unsupported_migration", "PostgreSQL 暂不支持变更带记录流程的模型定义")
	}
	var addition c.SchemaAddition
	var alteration c.SchemaAlteration
	var statements []string
	var args [][]any
	var err error
	retirement := len(d.Schema.Properties) < len(old.Schema.Properties) || pgRetirementChanged(old.Schema, d.Schema)
	if retirement {
		alteration, statements, args, err = pgRetirementPlan(old, d)
	} else if len(d.Schema.Properties) > len(old.Schema.Properties) || len(d.Schema.Indexes) > len(old.Schema.Indexes) {
		addition, statements, args, err = pgAdditionPlan(old, d)
	} else {
		alteration, statements, args, err = pgAlterationPlan(old, d)
	}
	if err != nil {
		return err
	}
	if err := preflightPGMigration(ctx, tx, old, addition, alteration, preview); err != nil {
		return err
	}
	if retirement || len(alteration.Widened) != 0 {
		budget := newFieldImpactBudget()
		budget.strict = true
		impact, err := scanFieldImpact(ctx, tx, old, d, budget, true)
		if err != nil {
			return err
		}
		if preview {
			result.FieldRetirement = impact
		} else {
			for _, field := range impact {
				if blocksFieldChange(field) {
					return problem(422, "field_retirement_blocked", "字段变更受阻，请重新预览存储计划")
				}
			}
		}
	}
	result.Statements = statements
	if preview {
		return nil
	}
	if err := executePGMigration(ctx, tx, spec, statements, args); err != nil {
		return err
	}
	body, err := json.Marshal(d)
	if err != nil {
		return err
	}
	// The original gate remains locked until the same transaction commits
	// both the physical changes and the replacement definition.
	_, err = tx.ExecContext(ctx, `UPDATE af_data_gates SET digest=$1,previous_digest=$2,operation_id=$3,
		status='prepared',definition=$4,storage_signature=$5 WHERE tenant_id=$6 AND definition_id=$7`,
		req.Digest, req.PreviousDigest, req.OperationID, string(body), signature, d.TenantID, d.ID)
	if err != nil {
		return err
	}
	result.Status = "prepared"
	return nil
}

func pgCreateManaged(ctx context.Context, tx *sql.Tx, req c.PrepareRequest, spec pgManagedTable, signature string, preview bool, result *c.PrepareResult) error {
	d := req.Definition
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT to_regclass($1) IS NOT NULL", "public."+pgManagedIdent(spec.name)).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return problem(409, "unmanaged_table", "目标已存在，不能接管未登记的物理表")
	}
	if d.Kind == c.KindLink && d.Link.Composition {
		// A new Link cannot own any parts before its physical table exists.
		var stale bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM af_data_composition_owners WHERE tenant_id=$1 AND link_id=$2)", d.TenantID, d.ID).Scan(&stale); err != nil {
			return err
		}
		if stale {
			return ownershipDrift()
		}
		if err := validatePlatformOwnerChange(ctx, tx, d, false, preview, true); err != nil {
			return err
		}
	}
	result.Statements = spec.statements()
	if preview {
		return nil
	}
	body, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO af_data_gates
        (tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature)
        VALUES($1,$2,$3,'',$4,'prepared',$5,$6)`, d.TenantID, d.ID, req.Digest, req.OperationID, string(body), signature)
	if postgresErrorCode(err) == "23505" {
		return pgPublicationConflict()
	}
	if err != nil {
		return err
	}
	for _, statement := range result.Statements {
		if _, err = tx.ExecContext(ctx, statement); err != nil {
			if postgresErrorCode(err) == "42P07" {
				return problem(409, "unmanaged_table", "表或索引名称已占用，请核对物理结构")
			}
			return err
		}
	}
	result.Status = "prepared"
	return verifyPostgresManagedTable(ctx, tx, spec)
}

func preflightPGMigration(ctx context.Context, tx *sql.Tx, old c.Definition, addition c.SchemaAddition, alteration c.SchemaAlteration, preview bool) error {
	before, err := postgresManagedTable(old)
	if err != nil {
		return err
	}
	if err := verifyPostgresManagedTable(ctx, tx, before); err != nil {
		return err
	}
	if err := preflightPGAddition(ctx, tx, old, addition); err != nil {
		return err
	}
	// A rebound index keeps its physical name. The catalog check above
	// proves ownership, so only the new key's uniqueness needs checking.
	if err := preflightPGUnique(ctx, tx, old, alteration.Rebound, nil); err != nil {
		return err
	}
	if len(alteration.Dropped) > 0 {
		if err := preflightPGRemoval(ctx, tx, old, alteration.Dropped, preview); err != nil {
			return err
		}
	}
	return nil
}

func executePGMigration(ctx context.Context, tx *sql.Tx, spec pgManagedTable, statements []string, args [][]any) error {
	for i, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt, args[i]...); err != nil {
			switch postgresErrorCode(err) {
			case "23505":
				return problem(422, "migration_unique_conflict", "现有数据与目标唯一索引冲突，请先处理重复值")
			case "42P07":
				return problem(409, "unmanaged_table", "索引名称已占用，请核对物理结构")
			}
			return err
		}
	}
	return verifyPostgresManagedTable(ctx, tx, spec)
}
