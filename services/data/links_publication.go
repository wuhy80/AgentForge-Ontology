package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Sources precede Schema and Link gates. A path may revisit the same
// registration from either direction, so compare every observed revision
// and acquire each row once in stable order, independent of join order.
func (h *handler) lockLinkSources(ctx context.Context, tx *sql.Tx, tenant string, publishing bool, plans ...*linkPlan) error {
	sources := map[string]string{}
	for _, plan := range plans {
		for _, tables := range [][]*mappedTable{plan.sourceTables, plan.targetTables} {
			for _, table := range tables {
				id, etag := table.source.ID, table.source.ETag
				if prior, ok := sources[id]; ok && prior != etag {
					return problem(409, "source_changed", "关联数据源配置已改变，请重新查询")
				}
				// SQLite registrations are immutable for the lifetime of Data
				// and have no af_data_sources row. Recheck the registered file.
				if table.source.Driver == "sqlite" {
					s, ok := h.sqliteMappingSource(tenant, id)
					if !ok || s.AllowWrites && !s.AllowLinkWrites || !s.current() || s.mappingSource().ETag != etag {
						return problem(409, "source_changed", "SQLite 关系来源已改变，请重新核对")
					}
					continue
				}
				sources[id] = etag
			}
		}
	}
	query := "SELECT etag FROM af_data_sources WHERE tenant_id=? AND id=?"
	if publishing {
		query += " FOR UPDATE"
	} else {
		query += " FOR SHARE"
	}
	query = h.platformBind(query)
	for _, id := range slices.Sorted(maps.Keys(sources)) {
		var etag string
		err := tx.QueryRowContext(ctx, query, tenant, id).Scan(&etag)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err != nil || etag != sources[id] {
			return problem(409, "source_changed", "关联数据源配置已改变，请重新查询或预览")
		}
	}
	return nil
}

// Endpoint gates always precede the Link gate. Managed instance writes hold an
// endpoint gate too, so relation changes and endpoint deletion serialize without
// relying on a check performed outside the transaction.
func (h *handler) linkGates(ctx context.Context, tx *sql.Tx, p c.Principal, plan *linkPlan, link *c.CurrentDefinition) error {
	return h.lockLinkGates(ctx, tx, p, plan, link, false)
}

func (h *handler) lockLinkGates(ctx context.Context, tx *sql.Tx, p c.Principal, plan *linkPlan, link *c.CurrentDefinition, readOnly bool) error {
	// The two endpoints are opened separately. Lock all source revisions
	// before taking endpoint gates so a change cannot mix two catalogs.
	if readOnly && (plan.postgres || sqliteBinding(plan.source.Definition.Schema)) && link != nil && link.Definition.Link.StorageBinding.Mode != "managed" {
		if err := h.lockLinkSources(ctx, tx, p.TenantID, false, plan); err != nil {
			return err
		}
	}
	shared := readOnly && link != nil && link.Definition.Link.StorageBinding.Mode == "managed"
	endpoints := []c.CurrentDefinition{plan.source, plan.target}
	if plan.contextModel != nil {
		endpoints = append(endpoints, *plan.contextModel)
	}
	sort.Slice(endpoints, func(i, j int) bool { return endpoints[i].Definition.ID < endpoints[j].Definition.ID })
	previous := ""
	for _, current := range endpoints {
		if current.Definition.ID == previous {
			continue
		}
		previous = current.Definition.ID
		if err := h.checkGate(ctx, tx, p, current, shared); err != nil {
			return err
		}
	}
	if link != nil {
		return h.checkGate(ctx, tx, p, *link, shared)
	}
	return nil
}

// Refuse an unmigrated composition store before closing a publication gate.
// Ordinary Links still work without these optional platform tables.
func (h *handler) publicationLinkPlan(ctx context.Context, d c.Definition) (*linkPlan, error) {
	plan, err := h.planLink(ctx, d)
	if err != nil || !d.Link.Composition {
		return plan, err
	}
	var count int
	err = h.cfg.Engine.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables
 WHERE table_schema=DATABASE() AND engine='InnoDB'
 AND table_name IN ('af_data_composition_locks','af_data_composition_owners')`).Scan(&count)
	if err == nil && count == 2 {
		return plan, nil
	}
	plan.close()
	if err != nil {
		return nil, err
	}
	return nil, problem(422, "composition_unavailable", "组合归属存储尚未就绪，请核对 Data 迁移 046 和 047")
}

func (h *handler) previewLink(ctx context.Context, req c.PrepareRequest) (c.PrepareResult, error) {
	result := c.PrepareResult{OperationID: req.OperationID, Status: "preview", Statements: []string{}}
	plan, err := h.publicationLinkPlan(ctx, req.Definition)
	if err != nil {
		return result, err
	}
	defer plan.close()
	if err = validateOwnerChange(ctx, h.cfg.Engine.DB(), req.Definition, false, true); err != nil {
		return result, err
	}
	var signature, status string
	err = h.cfg.Engine.DB().QueryRowContext(ctx, "SELECT storage_signature,status FROM af_data_gates WHERE tenant_id=? AND definition_id=?", req.Definition.TenantID, req.Definition.ID).Scan(&signature, &status)
	if err == nil {
		if status != "ready" {
			return result, problem(409, "publication_busy", "关系映射正在生效，请先恢复发布")
		}
		if !compatibleOwnerSignature(req.Definition, signature) {
			return result, problem(422, "unsupported_migration", "已生效的关系端点、存储映射和基数不能直接修改")
		}
		if req.Definition.Link.StorageBinding.Mode == "managed" {
			err = verifyLinkTable(ctx, h.cfg.Engine.DB(), req.Definition)
			if err == nil {
				err = checkLinkTopology(ctx, h.cfg.Engine.DB(), req.Definition, nil, false)
			}
		}
		return result, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	if req.Definition.Link.StorageBinding.Mode == "managed" {
		var exists int
		if err = h.cfg.Engine.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?", linkTableName(req.Definition.ID)).Scan(&exists); err != nil {
			return result, err
		}
		if exists != 0 {
			return result, problem(409, "unmanaged_table", "目标存在未纳管关系表，不能直接接管")
		}
		statement, e := linkDDL(req.Definition)
		if e != nil {
			return result, e
		}
		result.Statements = []string{statement}
	}
	return result, nil
}

// A failed replay must not let Metadata release its guard while the original
// operation still owns a closed gate. Also handle an ambiguous commit result.
func (h *handler) linkPreparationError(ctx context.Context, req c.PrepareRequest, closed bool, failure error) error {
	if failure == nil {
		return nil
	}
	if !closed {
		var operation, status, sum string
		const lookup = "SELECT operation_id,status,digest FROM af_data_gates WHERE tenant_id=? AND definition_id=?"
		err := h.cfg.Engine.DB().QueryRowContext(ctx, h.platformBind(lookup), req.Definition.TenantID, req.Definition.ID).Scan(&operation, &status, &sum)
		closed = err == nil && operation == req.OperationID && sum == req.Digest && (status == "preparing" || status == "prepared")
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			closed = true
		}
	}
	if closed {
		// writeError follows wrapped apiErrors. Keep a closed operation resumable.
		return fmt.Errorf("resume closed link publication: %v", failure)
	}
	return failure
}

func linkPreflightError(err error) error {
	var rejected *apiError
	if errors.As(err, &rejected) && (rejected.status == 403 || rejected.status == 404 || (rejected.status == 409 && rejected.code != "publication_conflict" && rejected.code != "publication_busy")) {
		return problem(422, rejected.code, rejected.message)
	}
	return err
}

// Only an unbound current Link with the same structure may acquire a first
// mapping when Metadata declares a previous digest but Data has no gate.
func (h *handler) validateLinkUpgrade(ctx context.Context, req c.PrepareRequest) error {
	previous, err := h.current(ctx, req.Definition.TenantID, req.Definition.ID)
	if err != nil {
		return err
	}
	if previous.ETag != req.PreviousDigest || previous.Definition.Kind != c.KindLink || previous.Definition.ID != req.Definition.ID || previous.Definition.Link == nil || previous.Definition.Link.StorageBinding != nil {
		return problem(409, "publication_conflict", "原关系定义并非可升级的未绑定当前定义")
	}
	before, after := *previous.Definition.Link, *req.Definition.Link
	before.ForwardName, before.ReverseName = "", ""
	after.ForwardName, after.ReverseName = "", ""
	after.StorageBinding = nil
	if digest(before) != digest(after) {
		return problem(422, "unsupported_migration", "补充映射不能同时改变原关系结构")
	}
	return nil
}

func (h *handler) prepareLink(ctx context.Context, req c.PrepareRequest) (result c.PrepareResult, failure error) {
	result = c.PrepareResult{OperationID: req.OperationID, Status: "prepared", Statements: []string{}}
	closed := false
	defer func() { failure = h.linkPreparationError(ctx, req, closed, failure) }()
	plan, err := h.publicationLinkPlan(ctx, req.Definition)
	if err != nil {
		return result, linkPreflightError(err)
	}
	defer plan.close()
	// Upgrading a metadata-only active Link has a previous digest but no gate.
	// Validate that precise prior definition rather than silently taking ownership.
	upgrade := false
	if req.PreviousDigest != "" {
		var present int
		if err = h.cfg.Engine.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM af_data_gates WHERE tenant_id=? AND definition_id=?", req.Definition.TenantID, req.Definition.ID).Scan(&present); err != nil {
			return result, err
		}
		if present == 0 {
			if err = h.validateLinkUpgrade(ctx, req); err != nil {
				return result, err
			}
			upgrade = true
		}
	}
	initial, ready := false, false
	signature := linkStorageSignature(req.Definition)
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		// Source configuration updates lock this same row before checking gates.
		// Persisting the binding under it closes the concurrent retargeting gap.
		if sqliteBinding(plan.source.Definition.Schema) {
			if err := h.lockLinkSources(ctx, tx, req.Definition.TenantID, true, plan); err != nil {
				return err
			}
		} else if len(plan.sourceTables) != 0 {
			var etag string
			if err := tx.QueryRowContext(ctx, "SELECT etag FROM af_data_sources WHERE tenant_id=? AND id=? FOR UPDATE", req.Definition.TenantID, plan.sourceTables[0].source.ID).Scan(&etag); err != nil {
				return err
			}
			if etag != plan.sourceTables[0].source.ETag {
				return problem(409, "source_changed", "关系数据源配置已改变，请重新预览")
			}
		}
		if err := h.linkGates(ctx, tx, c.Principal{TenantID: req.Definition.TenantID}, plan, nil); err != nil {
			return err
		}
		var oldDigest, oldSignature, oldOperation, status string
		err := tx.QueryRowContext(ctx, "SELECT digest,storage_signature,operation_id,status FROM af_data_gates WHERE tenant_id=? AND definition_id=? FOR UPDATE", req.Definition.TenantID, req.Definition.ID).Scan(&oldDigest, &oldSignature, &oldOperation, &status)
		body, _ := json.Marshal(req.Definition)
		if errors.Is(err, sql.ErrNoRows) {
			if req.PreviousDigest != "" && !upgrade {
				return problem(409, "publication_conflict", "原关系映射不存在")
			}
			if req.Definition.Link.StorageBinding.Mode == "managed" {
				var exists int
				if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?", linkTableName(req.Definition.ID)).Scan(&exists); err != nil {
					return err
				}
				if exists != 0 {
					return problem(409, "unmanaged_table", "目标存在未纳管关系表，不能直接接管")
				}
			}
			if err = validateOwnerChange(ctx, tx, req.Definition, false, false); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO af_data_gates (tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature) VALUES (?,?,?,?,?,'preparing',?,?)", req.Definition.TenantID, req.Definition.ID, req.Digest, req.PreviousDigest, req.OperationID, string(body), signature)
			initial = true
			return err
		}
		if err != nil {
			return err
		}
		if oldOperation == req.OperationID {
			if oldDigest != req.Digest || oldSignature != signature {
				return problem(409, "publication_conflict", "同一发布操作不能改变关系内容")
			}
			ready = status == "ready"
			return nil
		}
		if status != "ready" {
			return problem(409, "publication_busy", "其他关系发布尚未恢复")
		}
		if oldDigest != req.PreviousDigest {
			return problem(409, "publication_conflict", "当前关系映射摘要已改变")
		}
		if !compatibleOwnerSignature(req.Definition, oldSignature) {
			return problem(422, "unsupported_migration", "已生效的关系端点、存储映射和基数不能直接修改")
		}
		if err = validateOwnerChange(ctx, tx, req.Definition, false, false); err != nil {
			return err
		}
		if err := checkLinkTopology(ctx, tx, req.Definition, nil, true); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE af_data_gates SET digest=?,previous_digest=?,operation_id=?,status='preparing',definition=?,storage_signature=? WHERE tenant_id=? AND definition_id=?", req.Digest, req.PreviousDigest, req.OperationID, string(body), signature, req.Definition.TenantID, req.Definition.ID)
		return err
	})
	if err != nil {
		return result, err
	}
	closed = !ready
	if ready {
		result.Status = "ready"
		return result, nil
	}
	// The gate is durably closed. All later failures must retain the resumable
	// publication, so wrap even validation errors into an internal storage failure.
	if req.Definition.Link.StorageBinding.Mode == "managed" {
		statement, e := linkDDL(req.Definition)
		if e != nil {
			return result, fmt.Errorf("compile closed link publication: %w", e)
		}
		var exists int
		err = h.cfg.Engine.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?", linkTableName(req.Definition.ID)).Scan(&exists)
		if err == nil && exists == 0 {
			_, err = h.cfg.Engine.DB().ExecContext(ctx, statement)
		}
		if err != nil {
			return result, fmt.Errorf("apply link publication: %w", err)
		}
		if err = verifyLinkTable(ctx, h.cfg.Engine.DB(), req.Definition); err != nil {
			return result, fmt.Errorf("verify link publication: %w", err)
		}
		if err = checkLinkTopology(ctx, h.cfg.Engine.DB(), req.Definition, nil, false); err != nil {
			return result, err
		}
		if initial {
			result.Statements = []string{statement}
		}
	} else {
		fresh, e := h.planLink(ctx, req.Definition)
		if e != nil {
			return result, fmt.Errorf("verify closed external link: %w", e)
		}
		fresh.close()
	}
	_, err = h.cfg.Engine.DB().ExecContext(ctx, "UPDATE af_data_gates SET status='prepared' WHERE tenant_id=? AND definition_id=? AND operation_id=? AND digest=? AND status IN ('preparing','prepared')", req.Definition.TenantID, req.Definition.ID, req.OperationID, req.Digest)
	return result, err
}
