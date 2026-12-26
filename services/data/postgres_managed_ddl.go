package data

import (
	"fmt"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type pgManagedColumn struct {
	name, dataType            string
	nullable, binaryCollation bool
}
type pgManagedIndex struct {
	name            string
	columns         []string
	unique, primary bool
	fulltext        bool
}
type pgManagedForeignKey struct{ name, column, target string }
type pgManagedTable struct {
	name        string
	inherited   bool
	columns     []pgManagedColumn
	indexes     []pgManagedIndex
	foreignKeys []pgManagedForeignKey
}

func pgManagedIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// postgresManagedTable builds the same physical description for preview,
// initial publication and catalog verification. It never plans an upgrade.
func postgresManagedTable(d c.Definition) (pgManagedTable, error) {
	if len(d.TenantID) > 128 {
		return pgManagedTable{}, problem(422, "invalid_tenant", "租户标识超过存储上限")
	}
	if d.Enum != nil || d.Action != nil || d.Function != nil || d.Schema != nil && d.Link != nil {
		return pgManagedTable{}, problem(422, "unsupported", "PostgreSQL 托管表只接受单个 Schema 或 Link 定义")
	}
	switch d.Kind {
	case c.KindSchema:
		s := d.Schema
		if s == nil || s.StorageBinding != nil || s.Mode != "schema_2_db" || s.StorageLayout != "single" {
			return pgManagedTable{}, problem(422, "unsupported", "PostgreSQL 仅支持平台托管单表")
		}
		// Metadata already flattened inherited declarations. Each Schema has
		// its own managed table, including an empty table for abstract types.
		if err := validateSchema(d); err != nil {
			return pgManagedTable{}, err
		}
		return pgInitialSchemaTable(tableName(d.ID), s)
	case c.KindLink:
		if err := validateLinkDefinition(d); err != nil {
			return pgManagedTable{}, err
		}
		l := d.Link
		if l.StorageBinding.Mode != "managed" {
			return pgManagedTable{}, problem(422, "unsupported_link_mapping", "PostgreSQL 仅支持托管关系")
		}
		return pgInitialLinkTable(linkTableName(d.ID), l), nil
	default:
		return pgManagedTable{}, problem(422, "unsupported", "PostgreSQL 托管表只支持 Schema 和 Link")
	}
}

const pgManagedTimestamp = "timestamp(6) with time zone"

func pgManagedIDColumn(name string) pgManagedColumn {
	return pgManagedColumn{name: name, dataType: "character varying(36)", binaryCollation: true}
}

func pgManagedBase(name string) pgManagedTable {
	return pgManagedTable{name: name, columns: []pgManagedColumn{
		{name: "tenant_id", dataType: "character varying(128)", binaryCollation: true},
		pgManagedIDColumn("id"),
	}}
}

func pgInitialSchemaTable(name string, schema *c.Schema) (pgManagedTable, error) {
	spec := pgManagedBase(name)
	spec.inherited = schema.BaseSchemaRef != nil || len(schema.RetainedDeclarations) > 0
	spec.columns = append(spec.columns, pgManagedIDColumn("etag"))
	fields := make(map[string]string, len(schema.Properties))
	for _, p := range schema.Properties {
		if p.Mapping != nil || storedCalculation(p) {
			return pgManagedTable{}, problem(422, "unsupported", "PostgreSQL 托管表暂不支持属性映射或存储计算属性")
		}
		if p.Calculation != nil {
			continue // Virtual properties have no physical column.
		}
		if len(p.Default) > 0 {
			if _, err := managedFieldValue(p, p.Default, true); err != nil {
				return pgManagedTable{}, err
			}
		}
		col := pgManagedColumn{name: columnName(p.ID), nullable: p.Nullable}
		switch p.DataType {
		case "string":
			col.dataType, col.binaryCollation = "character varying(255)", true
		case "text", "longtext":
			col.dataType, col.binaryCollation = "text", true
		case "uuid":
			col.dataType, col.binaryCollation = "character varying(36)", true
		case "int64":
			col.dataType = "bigint"
		case "boolean":
			col.dataType = "boolean"
		case "timestamp":
			col.dataType = pgManagedTimestamp
		case "decimal":
			col.dataType = fmt.Sprintf("numeric(%d,%d)", p.Precision, p.Scale)
		default:
			return pgManagedTable{}, problem(422, "unsupported", "PostgreSQL 不支持该属性类型")
		}
		fields[p.ID] = col.name
		spec.columns = append(spec.columns, col)
	}
	spec.indexes = append(spec.indexes, pgManagedIndex{
		name: name + "_pkey", columns: []string{"tenant_id", "id"}, unique: true, primary: true,
	})
	for _, idx := range schema.Indexes {
		// Index names share a schema-wide namespace. The 37-byte physical
		// table name leaves room for a stable suffix without server truncation.
		index := pgManagedIndex{name: name + "_ix_" + digest(idx.ID)[:20], unique: idx.Unique}
		switch idx.Type {
		case "":
			index.columns = []string{"tenant_id"}
		case "fulltext":
			// The GIN key is a single text[] expression, with no tenant prefix.
			if idx.Unique || len(idx.FieldIDs) != 1 {
				return pgManagedTable{}, problem(422, "invalid_fulltext_index", "全文索引只支持单个文本属性且不能唯一")
			}
			index.fulltext = true
		default:
			return pgManagedTable{}, problem(422, "unsupported", "PostgreSQL 托管表不支持该索引类型")
		}
		for _, id := range idx.FieldIDs {
			column, ok := fields[id]
			if !ok {
				return pgManagedTable{}, problem(422, "invalid_index", "索引必须绑定已存储属性的稳定 ID")
			}
			index.columns = append(index.columns, column)
		}
		spec.indexes = append(spec.indexes, index)
	}
	return spec, nil
}

func pgInitialLinkTable(name string, link *c.Link) pgManagedTable {
	spec := pgManagedBase(name)
	spec.columns = append(spec.columns, pgManagedIDColumn("source_id"), pgManagedIDColumn("target_id"), pgManagedIDColumn("etag"))
	if link.Temporal {
		spec.columns = append(spec.columns,
			pgManagedColumn{name: "valid_from", dataType: pgManagedTimestamp},
			pgManagedColumn{name: "valid_to", dataType: pgManagedTimestamp, nullable: true})
	}
	if link.Ordered {
		spec.columns = append(spec.columns, pgManagedColumn{name: "order_key", dataType: "bigint"})
	}
	if len(link.Properties) > 0 {
		spec.columns = append(spec.columns, pgManagedColumn{name: "edge_values", dataType: "jsonb", nullable: true})
	}
	endpoint := func(column, id string) {
		spec.foreignKeys = append(spec.foreignKeys, pgManagedForeignKey{
			name: name + "_" + column + "_fk", column: column, target: tableName(id),
		})
	}
	endpoint("source_id", link.SourceSchemaID)
	endpoint("target_id", link.TargetSchemaID)
	if link.ContextSchemaID != "" {
		spec.columns = append(spec.columns, pgManagedIDColumn("context_id"))
		endpoint("context_id", link.ContextSchemaID)
	}
	for _, edge := range managedEdgeIndexes(link) {
		primary := edge.name == "PRIMARY"
		indexName := name + "_" + edge.name
		if primary {
			indexName = name + "_pkey"
		}
		spec.indexes = append(spec.indexes, pgManagedIndex{name: indexName, columns: edge.columns, unique: edge.unique, primary: primary})
	}
	return spec
}

func (spec pgManagedTable) statements() []string {
	table := "public." + pgManagedIdent(spec.name)
	var parts, indexes []string
	for _, col := range spec.columns {
		part := pgManagedIdent(col.name) + " " + col.dataType
		if col.binaryCollation {
			part += ` COLLATE "C"`
		}
		if !col.nullable {
			part += " NOT NULL"
		}
		parts = append(parts, part)
	}
	for _, index := range spec.indexes {
		columns := make([]string, len(index.columns))
		for i, column := range index.columns {
			columns[i] = pgManagedIdent(column)
		}
		keys := "(" + strings.Join(columns, ",") + ")"
		if index.primary {
			parts = append(parts, "CONSTRAINT "+pgManagedIdent(index.name)+" PRIMARY KEY "+keys)
			continue
		}
		if index.fulltext {
			keys = "USING gin (public.af_data_bigrams(" + columns[0] + "::text))"
		}
		prefix := "CREATE INDEX "
		if index.unique {
			prefix = "CREATE UNIQUE INDEX "
		}
		indexes = append(indexes, prefix+pgManagedIdent(index.name)+" ON "+table+" "+keys)
	}
	for _, fk := range spec.foreignKeys {
		parts = append(parts, "CONSTRAINT "+pgManagedIdent(fk.name)+` FOREIGN KEY ("tenant_id",`+pgManagedIdent(fk.column)+
			") REFERENCES public."+pgManagedIdent(fk.target)+` ("tenant_id","id") ON DELETE RESTRICT ON UPDATE RESTRICT`)
	}
	return append([]string{"CREATE TABLE " + table + " (" + strings.Join(parts, ",") + ")"}, indexes...)
}
