package data

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// A new managed FULLTEXT publication must start from the previous complete
// physical shape. A target-shaped index is recovery evidence only after this
// exact operation has durably closed admission; it is not proof that an
// operator-created index used the required stopword settings.
func (h *handler) verifyForwardFulltextBaseline(ctx context.Context, req c.PrepareRequest, tables []*mappedTable, allowResume bool, expectedCatalog string) error {
	if req.Definition.Schema.Mode != "schema_2_db" || !hasFulltext(req.Definition.Schema) {
		return nil
	}
	bad := func() error {
		return problem(422, "source_drift", "全文发布前的来源目录与原已纳管结构不一致，请核对漂移后重试")
	}
	var operation, signature, raw, status string
	err := h.cfg.Engine.DB().QueryRowContext(ctx, "SELECT operation_id,digest,definition,status FROM af_data_gates WHERE tenant_id=? AND definition_id=?", req.Definition.TenantID, req.Definition.ID).Scan(&operation, &signature, &raw, &status)
	if errors.Is(err, sql.ErrNoRows) {
		if req.PreviousDigest != "" {
			return bad()
		}
		for _, table := range tables {
			if table.exists {
				return bad()
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	if allowResume && operation == req.OperationID && signature == req.Digest && raw == mappedDefinitionJSON(req.Definition) && (status == "preparing" || status == "prepared" || status == "ready") {
		return nil
	}
	if status != "ready" || signature != req.PreviousDigest {
		return bad()
	}
	var previous c.Definition
	if json.Unmarshal([]byte(raw), &previous) != nil || previous.Schema == nil || previous.Schema.Mode != "schema_2_db" || digest(previous) != req.PreviousDigest {
		return bad()
	}
	if err := mappedCompatibleUpdate(previous, req.Definition); err != nil {
		return err
	}
	oldTables, err := h.mappedTables(ctx, previous, false)
	if err != nil {
		return err
	}
	defer closeMappedTables(oldTables)
	if len(oldTables) != len(tables) {
		return bad()
	}
	for index, table := range oldTables {
		if table.locator() != tables[index].locator() || !table.exists || expectedCatalog != "" && table.catalog.Signature != expectedCatalog {
			return bad()
		}
		plan, err := mappedTablePlan(ctx, previous, oldTables, table)
		if err != nil {
			return err
		}
		if len(plan) != 0 {
			return bad()
		}
	}
	return nil
}

// lockMappedFulltext uses the same source session for its named lock, parser
// settings and all DDL. No global MySQL settings are changed. Source write
// admission is separately drained by blockMappedWriteGate before any DDL.
func lockMappedFulltext(ctx context.Context, table *mappedTable) (*sql.Conn, func(), error) {
	conn, err := table.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	name := "af_mapped_ft_" + digest([]string{table.namespace, table.name})[:48]
	var acquired sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?,0)", name).Scan(&acquired); err != nil || !acquired.Valid || acquired.Int64 != 1 {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		return nil, nil, problem(409, "publication_busy", "来源全文结构更新正在进行，请沿原发布稍后重试")
	}
	restore, err := fulltextSession(ctx, conn)
	if err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, func() {
		restore()
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var released sql.NullInt64
		if err := conn.QueryRowContext(cleanup, "SELECT RELEASE_LOCK(?)", name).Scan(&released); err != nil || !released.Valid || released.Int64 != 1 {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}, nil
}
