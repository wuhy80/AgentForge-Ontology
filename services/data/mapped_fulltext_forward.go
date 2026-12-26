package data

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// A new managed FULLTEXT publication must start from the previous complete
// physical shape. A target-shaped index is recovery evidence only after this
// exact operation has durably closed admission; it is not proof that an
// operator-created index used the required stopword settings.
func verifyForwardFulltextBaseline(ctx context.Context, req c.PrepareRequest, tables []*mappedTable, gate *mappedPublicationGate, allowResume bool, expectedCatalog string) error {
	if req.Definition.Schema.Mode != "schema_2_db" || !hasFulltext(req.Definition.Schema) {
		return nil
	}
	bad := func() error {
		return problem(422, "source_drift", "全文发布前的来源目录与原已纳管结构不一致，请核对漂移后重试")
	}
	if len(tables) != 1 || tables[0].source.Driver != "mysql" {
		return bad()
	}
	if gate == nil {
		if req.PreviousDigest != "" || tables[0].exists {
			return bad()
		}
		return nil
	}
	if allowResume && gate.operation == req.OperationID && gate.digest == req.Digest && gate.raw == mappedDefinitionJSON(req.Definition) &&
		(gate.status == "preparing" || gate.status == "prepared" || gate.status == "ready") {
		return nil
	}
	if gate.status != "ready" || gate.digest != req.PreviousDigest {
		return bad()
	}
	var previous c.Definition
	if json.Unmarshal([]byte(gate.raw), &previous) != nil || previous.Schema == nil || previous.Schema.Mode != "schema_2_db" ||
		previous.ID != req.Definition.ID || previous.TenantID != req.Definition.TenantID || digest(previous) != req.PreviousDigest {
		return bad()
	}
	if err := mappedCompatibleUpdate(previous, req.Definition); err != nil {
		return err
	}
	// The primary binding and all previous field mappings are immutable.
	// Refresh the catalog after draining writes, reusing this exact source:
	// opening a second platform connection here could wait on our own gate.
	old := *tables[0]
	old.properties = previous.Schema.Properties
	catalog, err := readSourceTable(ctx, old.db, old.source, old.namespace, old.name)
	if err != nil {
		return err
	}
	if expectedCatalog != "" && catalog.Signature != expectedCatalog {
		return bad()
	}
	old.catalog, old.exists = catalog, true
	plan, err := mappedTablePlan(ctx, previous, []*mappedTable{&old}, &old)
	if err != nil {
		return err
	}
	if len(plan) != 0 {
		return bad()
	}
	return nil
}

func mappedFulltextLockName(table *mappedTable) string {
	return "af_mapped_ft_" + digest([]string{table.namespace, table.name})[:48]
}

// lockMappedFulltext uses the same source session for its named lock, parser
// settings and all DDL. No global MySQL settings are changed. Source write
// admission is separately drained by blockMappedWriteGate before any DDL.
func lockMappedFulltext(ctx context.Context, table *mappedTable) (*sql.Conn, func(), error) {
	conn, err := table.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	name := mappedFulltextLockName(table)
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
