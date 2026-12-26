package data

// Source writes are explicitly enabled per definition. Runtime requests never
// create these control tables, change source credentials, or enable a source.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	mysql "github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

var mappedWriteMigrations = []storage.Migration{
	{ID: "001_source_write_identity", SQL: `CREATE TABLE af_source_write_identity (id TINYINT NOT NULL PRIMARY KEY, tenant_id VARBINARY(128) NOT NULL, source_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, secret BINARY(32) NOT NULL, CONSTRAINT ck_source_write_identity CHECK(id=1)) ENGINE=InnoDB`},
	{ID: "002_source_write_gates", SQL: `CREATE TABLE af_source_write_gates (tenant_id VARBINARY(128) NOT NULL, schema_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, definition_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, table_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, catalog_signature CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, status VARCHAR(16) NOT NULL, operation_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, PRIMARY KEY(tenant_id,schema_id), UNIQUE KEY source_write_target(table_key)) ENGINE=InnoDB`},
	{ID: "003_source_write_receipts", SQL: `CREATE TABLE af_source_write_receipts (tenant_id VARBINARY(128) NOT NULL, schema_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, subject_id VARBINARY(255) NOT NULL, operation VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, request_key VARBINARY(128) NOT NULL, request_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, response LONGTEXT NOT NULL, PRIMARY KEY(tenant_id,schema_id,subject_id,operation,request_key)) ENGINE=InnoDB`},
	{ID: "004_source_write_outbox", SQL: `CREATE TABLE af_source_write_outbox (id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY, tenant_id VARBINARY(128) NOT NULL, schema_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, entity_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, event_type VARCHAR(40) NOT NULL, payload LONGTEXT NOT NULL, created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)) ENGINE=InnoDB`},
	{ID: "005_source_shared_owners", SQL: `CREATE TABLE af_source_write_shared_owners (tenant_id VARBINARY(128) NOT NULL, source_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, secret BINARY(32) NOT NULL, PRIMARY KEY(tenant_id,source_id)) ENGINE=InnoDB`},
}

type mappedWriteState struct {
	secret []byte
	digest string
	status string
}

func missingSourceControls(err error) bool {
	var my *mysql.MySQLError
	return errors.As(err, &my) && my.Number == 1146 || postgresErrorCode(err) == "42P01"
}

func mappedWriteUnsupported(reason string) error {
	return problem(422, reason, "当前来源尚未具备已认证的实例写入能力（"+reason+"）")
}

// Validate the complete physical scope before allowing a mutation. A source
// account having UPDATE privileges is not itself a write certification.
func validateMappedWriteTable(ctx context.Context, d c.Definition, tables []*mappedTable) error {
	if !mappedWriteScope(tables) {
		return mappedWriteUnsupported("mapped_write_scope_unsupported")
	}
	t := tables[0]
	if t.source.Driver == "sqlite" {
		tx, err := t.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return validateSQLiteWriteSnapshot(ctx, tx, t)
	}
	if t.source.Driver == "postgresql" {
		return validatePostgresWriteTable(ctx, d, tables)
	}
	if err := requireMappedWriteCatalogVisibility(ctx, t); err != nil {
		return err
	}
	if err := validateMappedCatalog(tables); err != nil {
		return err
	}
	key, ok := t.column(t.keyColumn)
	if !ok || key.Generated || key.Nullable || key.MaxLength != 36 || sourceKeyType(key) != "string" {
		return mappedWriteUnsupported("mapped_write_key_unsupported")
	}
	collations, err := mappedWriteCollations(ctx, t)
	if err != nil {
		return err
	}
	keyCollation := collations[t.keyColumn]
	if keyCollation != "ascii_bin" && keyCollation != "utf8mb4_0900_bin" {
		return mappedWriteUnsupported("mapped_write_key_unsupported")
	}
	expected := map[string]bool{t.keyColumn: true}
	if t.tenantColumn != "" {
		if err := validateSharedWritePartition(ctx, t, collations); err != nil {
			return err
		}
		expected[t.tenantColumn] = true
	}
	for _, p := range d.Schema.Properties {
		if p.Mapping.Column == t.keyColumn {
			return mappedWriteUnsupported("mapped_write_key_property_unsupported")
		}
		column, ok := t.column(p.Mapping.Column)
		if !ok || !mappedWriteColumnMatches(t, p, column, collations[p.Mapping.Column]) {
			return mappedWriteUnsupported("mapped_write_columns_unsupported")
		}
		expected[p.Mapping.Column] = true
	}
	if len(expected) != len(t.catalog.Columns) {
		return mappedWriteUnsupported("mapped_write_columns_unsupported")
	}
	for _, col := range t.catalog.Columns {
		if !expected[col.Name] || col.Generated {
			return mappedWriteUnsupported("mapped_write_columns_unsupported")
		}
	}
	var engine, collation string
	if err := t.db.QueryRowContext(ctx, "SELECT engine,table_collation FROM information_schema.tables WHERE table_schema=? AND table_name=?", t.namespace, t.name).Scan(&engine, &collation); err != nil {
		return err
	}
	if !strings.EqualFold(engine, "InnoDB") || collation != "utf8mb4_0900_bin" {
		return mappedWriteUnsupported("mapped_write_storage_unsupported")
	}
	var triggers, unsafeForeignKeys int
	if err := t.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.triggers WHERE event_object_schema=? AND event_object_table=?", t.namespace, t.name).Scan(&triggers); err != nil {
		return err
	}
	if err := t.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.referential_constraints rc JOIN information_schema.key_column_usage kc ON kc.constraint_schema=rc.constraint_schema AND kc.constraint_name=rc.constraint_name AND kc.table_name=rc.table_name WHERE ((kc.table_schema=? AND kc.table_name=?) OR (kc.referenced_table_schema=? AND kc.referenced_table_name=?)) AND (? OR rc.delete_rule NOT IN ('RESTRICT','NO ACTION') OR rc.update_rule NOT IN ('RESTRICT','NO ACTION'))", t.namespace, t.name, t.namespace, t.name, t.tenantColumn != "").Scan(&unsafeForeignKeys); err != nil {
		return err
	}
	if triggers != 0 || unsafeForeignKeys != 0 {
		return mappedWriteUnsupported("mapped_write_effects_unsupported")
	}
	return validateReverseIndexes(d, tables)
}

func mappedWriteCollations(ctx context.Context, table *mappedTable) (map[string]string, error) {
	rows, err := table.db.QueryContext(ctx, "SELECT column_name,collation_name FROM information_schema.columns WHERE table_schema=? AND table_name=?", table.namespace, table.name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]string{}
	for rows.Next() {
		var name string
		var collation sql.NullString
		if err := rows.Scan(&name, &collation); err != nil {
			return nil, err
		}
		result[name] = collation.String
	}
	return result, rows.Err()
}

func mappedWriteColumnMatches(table *mappedTable, property c.Property, column c.SourceColumn, collation string) bool {
	if !mappedManagedColumnMatches(table, property, column) {
		return false
	}
	switch property.DataType {
	case "string", "text", "longtext":
		return collation == "utf8mb4_0900_bin"
	case "uuid":
		return collation == "ascii_bin" || collation == "utf8mb4_0900_bin"
	}
	return collation == ""
}

// SHOW GRANTS exposes the account's direct grants. Require schema-wide SELECT
// and TRIGGER plus global REFERENCES (or SELECT) visibility so a missing catalog
// row proves absence, including inbound foreign keys from other source schemas.
// Role grants and wildcard database patterns are deliberately not certified.
func requireMappedWriteCatalogVisibility(ctx context.Context, table *mappedTable) error {
	rows, err := table.db.QueryContext(ctx, "SHOW GRANTS")
	if err != nil {
		return err
	}
	defer rows.Close()
	grants := []string{}
	for rows.Next() {
		var grant string
		if err := rows.Scan(&grant); err != nil {
			return err
		}
		grants = append(grants, grant)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !mappedWriteCatalogGrants(grants, table.namespace) {
		return mappedWriteUnsupported("mapped_write_metadata_visibility_unsupported")
	}
	return nil
}

func mappedWriteCatalogGrants(grants []string, namespace string) bool {
	visible := map[string]bool{}
	globalCatalog := false
	for _, grant := range grants {
		if strings.HasPrefix(grant, "REVOKE ") {
			return false
		}
		privileges, rest, ok := strings.Cut(grant, " ON ")
		if !ok || !strings.HasPrefix(privileges, "GRANT ") {
			continue
		}
		scope, _, ok := strings.Cut(rest, " TO ")
		if !ok || (scope != "*.*" && scope != quote(namespace)+".*") {
			continue
		}
		for _, privilege := range strings.Split(strings.TrimPrefix(privileges, "GRANT "), ",") {
			privilege = strings.TrimSpace(privilege)
			if scope == "*.*" && (privilege == "REFERENCES" || privilege == "SELECT" || privilege == "ALL PRIVILEGES") {
				globalCatalog = true
			}
			if privilege == "ALL PRIVILEGES" {
				visible["SELECT"], visible["TRIGGER"] = true, true
			}
			visible[privilege] = true
		}
	}
	return visible["SELECT"] && visible["TRIGGER"] && globalCatalog
}

func sqliteControlsPresent(ctx context.Context, r mappedIdentityReader) (bool, error) {
	var exists bool
	err := r.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='af_source_write_gates')").Scan(&exists)
	return exists, err
}
func readMappedWriteState(ctx context.Context, table *mappedTable, current c.CurrentDefinition, lock *sql.Tx) (mappedWriteState, bool, error) {
	var state mappedWriteState
	tenant := current.Definition.TenantID
	var reader mappedIdentityReader = table.db
	if lock != nil {
		reader = lock
	}
	var err error
	if table.source.Driver == "sqlite" {
		if ok, e := sqliteControlsPresent(ctx, reader); e != nil || !ok {
			return state, false, e
		}
	}
	state.secret, err = mappedIdentitySecret(ctx, reader, table.source, tenant, lock != nil)
	if missingSourceControls(err) || errors.Is(err, sql.ErrNoRows) {
		return state, false, nil
	}
	if err != nil {
		return state, false, err
	}
	var key, signature string
	query := sourceControlSQL(table.source.Driver, "SELECT definition_digest,status,table_key,catalog_signature FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?")
	if lock != nil && table.source.Driver != "sqlite" {
		query += " FOR UPDATE"
	}
	err = reader.QueryRowContext(ctx, query, tenant, current.Definition.ID).Scan(&state.digest, &state.status, &key, &signature)
	if errors.Is(err, sql.ErrNoRows) {
		return state, false, nil
	}
	if err != nil {
		return state, false, err
	}
	if state.status != "ready" || state.digest != current.ETag || key != mappedWriteTableKey(table) || signature != table.catalog.Signature {
		return state, false, nil
	}
	return state, true, nil
}

func (h *handler) mappedMutationReadiness(ctx context.Context, current c.CurrentDefinition) (bool, string, error) {
	if d := current.Definition; sqliteBinding(d.Schema) && !h.sqliteWritable(d.TenantID, d.Schema.StorageBinding.DataSourceID) {
		return false, "sqlite_read_only", nil
	}
	if h.platformPostgres() {
		if current.Definition.Schema != nil && current.Definition.Schema.StorageBinding != nil && !singleMappedDefinition(current.Definition.Schema) {
			return false, "mapped_writes_unsupported", nil
		}
		var ready bool
		const gate = "SELECT EXISTS(SELECT 1 FROM af_data_gates WHERE tenant_id=$1 AND definition_id=$2 AND digest=$3 AND status='ready')"
		if err := h.cfg.Engine.DB().QueryRowContext(ctx, gate, current.Definition.TenantID, current.Definition.ID, current.ETag).Scan(&ready); err != nil {
			return false, "storage_unavailable", err
		}
		if !ready {
			return false, "mapping_unavailable", nil
		}
	}
	if h.cfg.Engine == nil {
		return false, "storage_unavailable", nil
	}
	tables, err := h.mappedTablesForWrite(ctx, current.Definition)
	if err != nil {
		return false, "mapped_write_unavailable", err
	}
	defer closeMappedTables(tables)
	if err = validateMappedWriteTable(ctx, current.Definition, tables); err != nil {
		var api *apiError
		if errors.As(err, &api) {
			return false, api.code, nil
		}
		return false, "mapped_write_unavailable", err
	}
	_, enabled, err := readMappedWriteState(ctx, tables[0], current, nil)
	if enabled {
		return true, "", err
	}
	return enabled, "mapped_write_not_initialized", err
}

// MappedWriteInitializationCode keeps driver diagnostics, connection strings
// and account details out of the maintenance command's log.
func MappedWriteInitializationCode(err error) string {
	var api *apiError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &api):
		return api.code
	case errors.Is(err, storage.ErrMigrationChanged), errors.Is(err, storage.ErrMigrationNeedsRepair):
		return "source_migration_needs_repair"
	case errors.Is(err, context.DeadlineExceeded):
		return "request_timeout"
	default:
		return "storage_error"
	}
}

// InitializeMappedWrites is an explicit maintenance command. It verifies the
// current definition, migrates source-owned control tables, and enables only
// that exact definition. It does not modify any business row or source setting.
func InitializeMappedWrites(ctx context.Context, cfg Config, tenantID, schemaID string) error {
	if cfg.Engine == nil || tenantID == "" || !uuidPattern.MatchString(schemaID) {
		return problem(400, "invalid_mapping", "来源写入初始化需要明确租户、Schema及Data存储")
	}
	h := newDataHandler(cfg)
	current, err := h.current(ctx, tenantID, schemaID)
	if err != nil {
		return err
	}
	tables, err := h.mappedTablesForWrite(ctx, current.Definition)
	if err != nil {
		return err
	}
	defer closeMappedTables(tables)
	if err := validateMappedWriteTable(ctx, current.Definition, tables); err != nil {
		var api *apiError
		if len(tables) == 1 && tables[0].source.Driver == "mysql" && errors.As(err, &api) && api.code == "mapped_write_metadata_visibility_unsupported" {
			var account string
			if tables[0].db.QueryRowContext(ctx, "SELECT CURRENT_USER()").Scan(&account) == nil {
				return fmt.Errorf("%w；初始化连接账号：%s", err, account)
			}
		}
		return err
	}
	table := tables[0]
	driver := table.source.Driver
	// Hold the platform publication lock during explicit enablement; source
	// mutations themselves use their source gate as the atomic admission barrier.
	return cfg.Engine.WithTx(ctx, func(platformTx *sql.Tx) error {
		p := c.Principal{TenantID: tenantID}
		if err := h.gate(ctx, platformTx, p, current); err != nil {
			return err
		}
		// MySQL source DDL commits independently. Check the platform gate
		// and current definition before creating even the migration journal.
		if driver == "mysql" {
			if err := storage.Migrate(ctx, table.db, "source_write", mappedWriteMigrations); err != nil {
				return err
			}
		}
		tx, err := table.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if driver == "sqlite" {
			links, e := h.readMappedWriteLinks(ctx, platformTx, tenantID, schemaID)
			if e != nil {
				return e
			}
			if len(links) != 0 && !table.source.SQLiteLinkWrites {
				return mappedWriteUnsupported("sqlite_links_read_only")
			}
			if e := validateSQLiteWriteSnapshot(ctx, tx, table); e != nil {
				return e
			}
			if e := initializeSQLiteWriteControls(ctx, tx); e != nil {
				return e
			}
		}
		if driver == "postgresql" {
			if err := initializePostgresWriteControls(ctx, tx); err != nil {
				return err
			}
		}
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return err
		}
		ownerTenant, ownerSource := tenantID, table.source.ID
		if table.tenantColumn != "" {
			ownerTenant, ownerSource = "", ""
		}
		if _, err := tx.ExecContext(ctx, sourceRegistrationSQL(driver, "INSERT INTO af_source_write_identity(id,tenant_id,source_id,secret) VALUES(1,?,?,?)", "id=id"), ownerTenant, ownerSource, secret); err != nil {
			return err
		}
		if table.tenantColumn != "" {
			if _, err := rand.Read(secret); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, sourceRegistrationSQL(driver, "INSERT INTO af_source_write_shared_owners(tenant_id,source_id,secret) VALUES(?,?,?)", "tenant_id=tenant_id"), tenantID, table.source.ID, secret); err != nil {
				return err
			}
		}
		if _, err := mappedIdentitySecret(ctx, tx, table.source, tenantID, true); err != nil {
			return err
		}
		var oldDigest, oldStatus string
		err = tx.QueryRowContext(ctx, sourceControlSQL(driver, "SELECT definition_digest,status FROM af_source_write_gates WHERE tenant_id=? AND schema_id=? FOR UPDATE"), tenantID, schemaID).Scan(&oldDigest, &oldStatus)
		if err == nil && (oldDigest != current.ETag || oldStatus != "ready") {
			return problem(409, "mapped_write_recovery_required", "来源写入正在切换，请恢复对应模型发布")
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err = tx.ExecContext(ctx, sourceRegistrationSQL(driver, "INSERT INTO af_source_write_gates(tenant_id,schema_id,definition_digest,table_key,catalog_signature,status,operation_id) VALUES(?,?,?,?,?,'ready','initialize')", "schema_id=schema_id"), tenantID, schemaID, current.ETag, mappedWriteTableKey(table), table.catalog.Signature); err != nil {
			return err
		}
		if _, ready, err := readMappedWriteState(ctx, table, current, tx); err != nil {
			return err
		} else if !ready {
			return mappedWriteUnsupported("mapped_write_target_conflict")
		}
		return tx.Commit()
	})
}

func mappedWriteETag(secret []byte, tenant, schema, definition string, instance c.Instance) string {
	instance.ETag = ""
	raw, _ := json.Marshal([]any{"mapped-write-state", tenant, schema, definition, instance})
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil))
}

func prepareMappedWriteProjection(ctx context.Context, tables []*mappedTable, current c.CurrentDefinition) error {
	if visible, err := hasMappedWriteControls(ctx, tables); err != nil || !visible {
		return err
	}
	table := tables[0]
	state, enabled, err := readMappedWriteState(ctx, table, current, nil)
	if err != nil {
		var my *mysql.MySQLError
		if table.source.Driver == "postgresql" && postgresErrorCode(err) == "42501" ||
			table.source.Driver == "mysql" && table.tenantColumn != "" && errors.As(err, &my) && (my.Number == 1142 || my.Number == 1143) {
			// Accounts that can read business rows without reading the write
			// controls do not receive authenticated write ETags.
			return nil
		}
		return err
	}
	if enabled {
		table.writeSecret, table.writeCurrent = state.secret, current
	}
	return nil
}

func stampMappedInstance(secret []byte, current c.CurrentDefinition, item c.Instance) (c.Instance, error) {
	if !validWriteID(sqliteBinding(current.Definition.Schema), item.ID) {
		return item, problem(409, "source_drift", "来源主键不满足规范写入身份约定")
	}
	values := make(map[string]json.RawMessage, len(item.Values))
	for _, p := range current.Definition.Schema.Properties {
		value, err := typedValue(p, item.Values[p.ID])
		if err != nil {
			return item, err
		}
		if p.DataType == "decimal" && value != nil {
			text := value.(string)
			parts := strings.SplitN(text, ".", 2)
			fraction := ""
			if len(parts) == 2 {
				fraction = parts[1]
			}
			fraction += strings.Repeat("0", p.Scale-len(fraction))
			whole := parts[0]
			if strings.Trim(whole, "-0") == "" && strings.Trim(fraction, "0") == "" {
				whole = "0"
			}
			value = whole
			if p.Scale > 0 {
				value = whole + "." + fraction
			}
		}
		raw, err := rawDatabaseValue(p, value)
		if err != nil {
			return item, err
		}
		values[p.ID] = raw
	}
	item.Values = values
	item.ETag = mappedWriteETag(secret, current.Definition.TenantID, current.Definition.ID, current.ETag, item)
	return item, nil
}
