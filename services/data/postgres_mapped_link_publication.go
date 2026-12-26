package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Check before opening sources and again under the Link gate. Only names can
// change on a bound external Link. Replays must identify the exact operation.
func (g *mappedPublicationGate) checkMappedLink(req c.PrepareRequest, step pgPublicationStep) error {
	if g == nil {
		if step == pgActivate {
			return pgPublicationConflict()
		}
		return nil
	}
	d := req.Definition
	var stored c.Definition
	if json.Unmarshal([]byte(g.raw), &stored) != nil || stored.TenantID != d.TenantID || stored.ID != d.ID ||
		stored.Kind != c.KindLink || stored.Link == nil || stored.Link.StorageBinding == nil ||
		digest(stored) != g.digest || linkStorageSignature(stored) != g.signature {
		return problem(500, "mapping_corrupt", "无法核对原关系定义和存储签名")
	}
	if step == pgActivate || step == pgPrepare && g.operation == req.OperationID {
		if g.operation != req.OperationID || g.digest != req.Digest || digest(d) != g.digest || linkStorageSignature(d) != g.signature ||
			step == pgPrepare && g.previous != req.PreviousDigest ||
			g.status != "prepared" && g.status != "ready" && !(step == pgPrepare && g.status == "preparing") {
			return pgPublicationConflict()
		}
		return nil
	}
	if g.status != "ready" {
		return problem(409, "publication_busy", "其他关系发布尚未恢复")
	}
	if (step == pgPrepare || req.PreviousDigest != "") && g.digest != req.PreviousDigest {
		return pgPublicationConflict()
	}
	if g.signature != linkStorageSignature(d) {
		return problem(422, "unsupported_migration", "已生效的关系端点、存储映射和基数不能直接修改")
	}
	return nil
}

// The planner opens the two single-table endpoints independently. Lock their
// common source before the endpoint gates and compare both observed versions.
func (h *handler) lockPostgresLinkSource(ctx context.Context, tx *sql.Tx, plan *linkPlan, publishing bool) error {
	d := plan.definition
	id := d.Link.StorageBinding.DataSourceID
	query := "SELECT etag FROM af_data_sources WHERE tenant_id=$1 AND id=$2"
	if publishing {
		query += " FOR UPDATE"
	} else {
		query += " FOR SHARE"
	}
	var etag string
	err := tx.QueryRowContext(ctx, query, d.TenantID, id).Scan(&etag)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	from, to := plan.sourceTables[0].source, plan.targetTables[0].source
	if err != nil || from.ID != id || to.ID != id || from.ETag != etag || to.ETag != etag {
		return problem(409, "source_changed", "关系数据源配置已改变，请重新预览")
	}
	return nil
}

func (h *handler) pgMappedLinkInputs(ctx context.Context, tx *sql.Tx, plan *linkPlan) error {
	d := plan.definition
	if err := h.lockPostgresLinkSource(ctx, tx, plan, true); err != nil {
		return err
	}
	if err := h.linkGates(ctx, tx, c.Principal{TenantID: d.TenantID}, plan, nil); err != nil {
		return err
	}
	for _, current := range []c.CurrentDefinition{plan.source, plan.target} {
		g, err := h.readMappedPublicationGate(ctx, tx, current.Definition, false)
		if err != nil {
			return err
		}
		var stored c.Definition
		if g == nil || g.digest != current.ETag || g.status != "ready" || g.signature != storageSignature(current.Definition) ||
			json.Unmarshal([]byte(g.raw), &stored) != nil || stored.Kind != c.KindSchema || stored.Schema == nil || stored.Schema.StorageBinding == nil ||
			stored.ID != current.Definition.ID || stored.TenantID != d.TenantID || digest(stored) != g.digest || storageSignature(stored) != g.signature {
			return problem(409, "mapping_unavailable", "关系端点的当前映射或存储签名不一致")
		}
	}
	return nil
}

func (h *handler) postgresMappedLinkPublication(ctx context.Context, req c.PrepareRequest, step pgPublicationStep) (result c.PrepareResult, failure error) {
	result = c.PrepareResult{OperationID: req.OperationID, Status: "preview", Statements: []string{}}
	d := req.Definition
	if err := h.validateQueryLink(d); err != nil {
		return result, err
	}
	g, err := h.readMappedPublicationGate(ctx, nil, d, false)
	if err != nil {
		return result, err
	}
	if err := g.checkMappedLink(req, step); err != nil {
		return result, err
	}
	replay := step == pgPrepare && g != nil && g.operation == req.OperationID
	closed := replay && g.status != "ready"
	if step == pgPrepare {
		defer func() { failure = h.linkPreparationError(ctx, req, closed, failure) }()
	}
	result.Status, err = h.pgMappedLinkPass(ctx, req, step, replay)
	if err != nil || result.Status != "preparing" {
		return result, err
	}
	// Admission is durably closed. Reopen both catalogs before marking the
	// operation prepared. A displaced or missing gate must never be recreated.
	closed = true
	result.Status, err = h.pgMappedLinkPass(ctx, req, pgPrepare, true)
	return result, err
}

func (h *handler) pgMappedLinkPass(ctx context.Context, req c.PrepareRequest, step pgPublicationStep, requireReplay bool) (string, error) {
	d := req.Definition
	plan, err := h.planLink(ctx, d)
	if err != nil {
		if step == pgPrepare {
			err = linkPreflightError(err)
		}
		return "", err
	}
	defer plan.close()
	status := "preview"
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if err := h.pgMappedLinkInputs(ctx, tx, plan); err != nil {
			return err
		}
		if step != pgPreview {
			if err := pgLockPublication(ctx, tx, linkTableName(d.ID)); err != nil {
				return err
			}
		}
		g, err := h.readMappedPublicationGate(ctx, tx, d, step != pgPreview)
		if err != nil {
			return err
		}
		if requireReplay && (g == nil || g.operation != req.OperationID) {
			return pgPublicationConflict()
		}
		if err := g.checkMappedLink(req, step); err != nil {
			return err
		}
		if g == nil && req.PreviousDigest != "" {
			if err := h.validateLinkUpgrade(ctx, req); err != nil {
				return err
			}
		}
		if step == pgPreview {
			return nil
		}
		if g != nil && g.operation == req.OperationID {
			status = g.status
			if step == pgActivate && status == "prepared" {
				status = "ready"
			} else if step == pgPrepare && status == "preparing" {
				status = "prepared"
			} else {
				return nil
			}
			const advance = "UPDATE af_data_gates SET status=? WHERE tenant_id=? AND definition_id=? AND operation_id=? AND digest=? AND status=?"
			return h.recordMappedProgress(ctx, tx, advance, status, d.TenantID, d.ID, req.OperationID, req.Digest, g.status)
		}
		status = "preparing"
		const insert = "INSERT INTO af_data_gates (tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature) VALUES (?,?,?,?,?,'preparing',?,?)"
		const update = "UPDATE af_data_gates SET digest=?,previous_digest=?,operation_id=?,status='preparing',definition=?,storage_signature=? WHERE tenant_id=? AND definition_id=?"
		body, signature := mappedDefinitionJSON(d), linkStorageSignature(d)
		if g == nil {
			err = h.recordMappedProgress(ctx, tx, insert, d.TenantID, d.ID, req.Digest, req.PreviousDigest, req.OperationID, body, signature)
		} else {
			err = h.recordMappedProgress(ctx, tx, update, req.Digest, req.PreviousDigest, req.OperationID, body, signature, d.TenantID, d.ID)
		}
		if postgresErrorCode(err) == "23505" {
			return pgPublicationConflict()
		}
		return err
	})
	return status, platformWriteError(err)
}
