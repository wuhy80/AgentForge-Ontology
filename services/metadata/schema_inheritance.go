package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

var schemaReferenceID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

func validateCompiledInheritance(d c.Definition) error {
	s := d.Schema
	if s == nil {
		return nil
	}
	if err := c.ValidateInheritedDroppedFields(s); err != nil {
		return problem(422, "invalid_schema_inheritance", err.Error())
	}
	if err := c.ValidateRetainedDeclarations(d.ID, s); err != nil {
		return problem(422, "invalid_schema_inheritance", err.Error())
	}
	if (s.Abstract || s.BaseSchemaRef != nil) && (s.Mode != "schema_2_db" || s.StorageLayout != "single" || s.StorageBinding != nil) {
		return problem(422, "invalid_schema_inheritance", "抽象及继承模型仅支持平台托管单表")
	}
	ancestors := map[string]bool{}
	if s.BaseSchemaRef != nil {
		if !schemaReferenceID.MatchString(s.BaseSchemaRef.ID) || len(s.AncestorIDs) == 0 || len(s.AncestorIDs) > c.MaxSchemaAncestors || s.AncestorIDs[len(s.AncestorIDs)-1] != s.BaseSchemaRef.ID {
			return problem(422, "invalid_schema_inheritance", "缺少有效的已编译祖先链")
		}
		for _, id := range s.AncestorIDs {
			if !schemaReferenceID.MatchString(id) || id == d.ID || ancestors[id] {
				return problem(422, "invalid_schema_inheritance", "祖先链含循环或无效标识")
			}
			ancestors[id] = true
		}
	} else if len(s.AncestorIDs) > 0 {
		return problem(422, "invalid_schema_inheritance", "无基类模型不能指定祖先链")
	}
	for _, p := range s.Properties {
		if p.InheritedFrom != "" && !ancestors[p.InheritedFrom] {
			mark, exists := c.RetainedDeclarationOrigin(s, "field", p.ID)
			if !exists || mark.DeclaredBy != p.InheritedFrom {
				return problem(422, "invalid_schema_inheritance", "继承字段来源不属于祖先链")
			}
		}
	}
	for _, idx := range s.Indexes {
		if idx.InheritedFrom != "" && !ancestors[idx.InheritedFrom] {
			mark, exists := c.RetainedDeclarationOrigin(s, "index", idx.ID)
			if !exists || mark.DeclaredBy != idx.InheritedFrom {
				return problem(422, "invalid_schema_inheritance", "继承索引来源不属于祖先链")
			}
		}
	}
	return nil
}

// The caller holds the tenant write guard. Inherited properties are compiled
// before ordinary field/formula/index validation sees the complete schema.
func (h *handler) canonicalInheritedDefinition(ctx context.Context, tx *metadataTx, p c.Principal, d *c.Definition, assignIDs bool) error {
	if d.Schema == nil {
		return canonicalDefinition(d, assignIDs)
	}
	if d.Schema.Mode == "schema_to_db" {
		d.Schema.Mode = "schema_2_db"
	}
	if d.Schema.StorageLayout == "" {
		d.Schema.StorageLayout = "single"
	}
	var previous *c.Definition
	var previousRaw sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT current_json FROM af_meta_definitions WHERE tenant_id=? AND id=? AND kind='schema'", d.TenantID, d.ID).Scan(&previousRaw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if previousRaw.Valid {
		old, err := parseDefinition(previousRaw)
		if err != nil {
			return err
		}
		previous = &old
	}
	var base *c.Definition
	if ref := d.Schema.BaseSchemaRef; ref != nil {
		if !schemaReferenceID.MatchString(ref.ID) || ref.ID == d.ID {
			return problem(422, "invalid_schema_base", "基类必须使用同租户的有效模型标识，不能继承自身")
		}
		seen := map[string]bool{d.ID: true}
		var reversed []c.Definition
		next := ref.ID
		for next != "" {
			if seen[next] || len(reversed) >= c.MaxSchemaAncestors {
				return problem(422, "schema_inheritance_cycle", "继承链循环或超过八层")
			}
			seen[next] = true
			var raw sql.NullString
			if err := tx.QueryRowContext(ctx, "SELECT current_json FROM af_meta_definitions WHERE tenant_id=? AND id=? AND kind='schema' AND status='active' AND current_json IS NOT NULL", d.TenantID, next).Scan(&raw); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return problem(422, "invalid_schema_base", "基类须为同租户当前已生效模型")
				}
				return err
			}
			if err := h.authorize(ctx, p, "definition.read", next, c.KindSchema); err != nil {
				return err
			}
			current, err := parseDefinition(raw)
			if err != nil {
				return err
			}
			if current.ID != next || current.Schema == nil || current.TenantID != d.TenantID {
				return problem(503, "invalid_schema_base", "基类权威定义不一致")
			}
			reversed = append(reversed, current)
			next = ""
			if current.Schema.BaseSchemaRef != nil {
				next = current.Schema.BaseSchemaRef.ID
			}
		}
		var compiled *c.Definition
		for i := len(reversed) - 1; i >= 0; i-- {
			value, err := c.CompileSchemaInheritance(reversed[i], compiled)
			if err != nil {
				return problem(409, "schema_inheritance_changed", "基类有效结构不一致，请先处理基类定义")
			}
			if !reflect.DeepEqual(value.Schema, reversed[i].Schema) {
				return problem(409, "schema_inheritance_changed", "基类有效结构已改变，请先处理基类定义")
			}
			compiled = &value
		}
		base = compiled
		root := reversed[len(reversed)-1].ID
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM af_meta_definitions WHERE tenant_id=? AND kind='schema' AND status<>'deleted' AND id<>? AND
 (id=? OR `+tx.currentOrDraftDescendant()+`)`, d.TenantID, d.ID, root, root, root).Scan(&count); err != nil {
			return err
		}
		if count >= c.MaxSchemaFamily {
			return problem(422, "schema_family_budget", "继承族最多包含32个模型（含草稿）")
		}
	}
	var compiled c.Definition
	var err error
	if previous != nil && previous.Schema != nil && !reflect.DeepEqual(previous.Schema.BaseSchemaRef, d.Schema.BaseSchemaRef) {
		compiled, err = c.CompileSchemaReparent(*previous, *d, base)
	} else {
		if err = c.RestoreOwnedRetainedDeclarations(previous, d); err == nil {
			compiled, err = c.CompileSchemaInheritance(*d, base)
		}
	}
	if err != nil {
		return problem(422, "invalid_schema_inheritance", err.Error())
	}
	*d = compiled
	return canonicalDefinition(d, assignIDs)
}

// Until coordinated family migrations exist, never publish one member's new
// inherited structure while descendants still carry the old effective model.
func guardSchemaInheritanceUpdate(ctx context.Context, tx *metadataTx, old, next c.Definition) error {
	if old.Schema == nil || next.Schema == nil {
		return nil
	}
	a, b := old.Schema, next.Schema
	if !reflect.DeepEqual(a.BaseSchemaRef, b.BaseSchemaRef) || a.Abstract != b.Abstract || !reflect.DeepEqual(a.AncestorIDs, b.AncestorIDs) {
		return problem(422, "inheritance_migration_required", "已发布模型的基类或抽象性质变更需要继承族迁移")
	}
	if reflect.DeepEqual(a.Properties, b.Properties) && reflect.DeepEqual(a.Indexes, b.Indexes) && reflect.DeepEqual(a.DroppedFieldIDs, b.DroppedFieldIDs) && reflect.DeepEqual(a.InheritedDroppedFields, b.InheritedDroppedFields) && reflect.DeepEqual(a.RetainedDeclarations, b.RetainedDeclarations) && a.Mode == b.Mode && a.StorageLayout == b.StorageLayout && reflect.DeepEqual(a.StorageBinding, b.StorageBinding) {
		return nil
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM af_meta_definitions WHERE tenant_id=? AND kind='schema' AND status<>'deleted' AND id<>? AND
 (`+tx.currentOrDraftDescendant()+`)`, old.TenantID, old.ID, old.ID, old.ID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return problem(422, "inheritance_migration_required", "基类存在当前或草稿后代，字段与索引变更需通过继承族迁移")
	}
	return nil
}

// This private directory is a consistent metadata snapshot, never authority to
// query a branch. Data reauthorizes every concrete schema and rechecks the set.
func (h *handler) schemaFamilyHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !platform.EqualSecret(platform.Bearer(r), h.cfg.ServiceToken) {
		writeProblem(w, problem(401, "service_unauthenticated", "需要有效服务身份"))
		return
	}
	tenant, id := r.Header.Get("X-Tenant-ID"), r.PathValue("id")
	if tenant == "" || len(tenant) > 128 || !schemaReferenceID.MatchString(id) || len(r.URL.Query()) > 0 {
		writeProblem(w, problem(400, "invalid_schema_family", "模型族请求无效"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		writeProblem(w, err)
		return
	}
	defer tx.Rollback()
	var rootRaw sql.NullString
	root := c.CurrentDefinition{}
	err = tx.QueryRowContext(ctx, "SELECT current_json,current_digest,status FROM af_meta_definitions WHERE tenant_id=? AND id=? AND kind='schema' AND status='active' AND current_json IS NOT NULL", tenant, id).Scan(&rootRaw, &root.ETag, &root.Status)
	if err != nil {
		writeProblem(w, err)
		return
	}
	root.Definition, err = parseDefinition(rootRaw)
	if err != nil {
		writeProblem(w, err)
		return
	}
	if root.Definition.ID != id || root.Definition.TenantID != tenant || root.Definition.Schema == nil {
		writeProblem(w, problem(503, "invalid_schema_family", "继承族根模型不一致"))
		return
	}
	out := c.SchemaFamily{RootID: id, Definitions: []c.CurrentDefinition{root}}
	rows, err := tx.QueryContext(ctx, `SELECT current_json,current_digest,status FROM af_meta_definitions WHERE tenant_id=? AND id<>? AND kind='schema' AND status='active' AND current_json IS NOT NULL AND `+tx.currentDescendant()+` ORDER BY id LIMIT ?`, tenant, id, id, c.MaxSchemaFamily)
	if err != nil {
		writeProblem(w, err)
		return
	}
	for rows.Next() {
		var raw sql.NullString
		entry := c.CurrentDefinition{}
		if err = rows.Scan(&raw, &entry.ETag, &entry.Status); err != nil {
			break
		}
		entry.Definition, err = parseDefinition(raw)
		if err != nil {
			break
		}
		if entry.Definition.TenantID != tenant || entry.Definition.Schema == nil || !slices.Contains(entry.Definition.Schema.AncestorIDs, id) {
			err = problem(503, "invalid_schema_family", "继承族权威结构不一致")
			break
		}
		out.Definitions = append(out.Definitions, entry)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		writeProblem(w, err)
		return
	}
	if len(out.Definitions) > c.MaxSchemaFamily {
		writeProblem(w, problem(422, "schema_family_budget", "继承族超过当前查询预算"))
		return
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		writeProblem(w, err)
		return
	}
	if len(encoded) > c.MaxDataResponseBytes {
		writeProblem(w, problem(422, "schema_family_budget", "继承族定义超过响应预算"))
		return
	}
	writeJSON(w, 200, out)
}

// A pending draft can still hold an ancestor reference. Family mutations
// must include it even when that link is absent from the current snapshot.
func (q metadataSQL) currentDescendant() string {
	return q.pick(`JSON_CONTAINS(current_json,JSON_QUOTE(?),'$.schema.ancestorIds')`,
		`(current_json::jsonb #> '{schema,ancestorIds}') @> jsonb_build_array(?::text)`)
}

func (q metadataSQL) currentOrDraftDescendant() string {
	return q.currentDescendant() + " OR " + q.pick(`JSON_CONTAINS(draft_json,JSON_QUOTE(?),'$.schema.ancestorIds')`,
		`(draft_json::jsonb #> '{schema,ancestorIds}') @> jsonb_build_array(?::text)`)
}
