package data

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func validateInheritanceRuntime(d c.Definition) error {
	s := d.Schema
	if s == nil {
		return nil
	}
	if err := c.ValidateInheritedDroppedFields(s); err != nil {
		return problem(422, "invalid_inherited_drops", err.Error())
	}
	if err := c.ValidateRetainedDeclarations(d.ID, s); err != nil {
		return problem(422, "invalid_inheritance", err.Error())
	}
	if (s.BaseSchemaRef != nil || s.Abstract) && (s.StorageBinding != nil || s.Mode != "schema_2_db" || s.StorageLayout != "single") {
		return problem(422, "inheritance_storage_unsupported", "继承和抽象类型仅支持平台托管单表")
	}
	if len(s.AncestorIDs) > c.MaxSchemaAncestors || s.BaseSchemaRef == nil && len(s.AncestorIDs) > 0 {
		return problem(422, "invalid_inheritance", "继承来源链不合法")
	}
	ancestors := map[string]bool{}
	for _, id := range s.AncestorIDs {
		if !uuidPattern.MatchString(id) || id == d.ID || ancestors[id] {
			return problem(422, "invalid_inheritance", "继承来源链不合法")
		}
		ancestors[id] = true
	}
	if s.BaseSchemaRef != nil && (!uuidPattern.MatchString(s.BaseSchemaRef.ID) || len(s.AncestorIDs) == 0 || s.AncestorIDs[len(s.AncestorIDs)-1] != s.BaseSchemaRef.ID) {
		return problem(422, "invalid_inheritance", "缺少当前基类的有效来源链")
	}
	for _, f := range s.Properties {
		if f.InheritedFrom != "" && !ancestors[f.InheritedFrom] {
			mark, exists := c.RetainedDeclarationOrigin(s, "field", f.ID)
			if !exists || mark.DeclaredBy != f.InheritedFrom {
				return problem(422, "invalid_inheritance", "继承属性来源不属于祖先链")
			}
		}
	}
	for _, idx := range s.Indexes {
		if idx.InheritedFrom != "" && !ancestors[idx.InheritedFrom] {
			mark, exists := c.RetainedDeclarationOrigin(s, "index", idx.ID)
			if !exists || mark.DeclaredBy != idx.InheritedFrom {
				return problem(422, "invalid_inheritance", "继承索引来源不属于祖先链")
			}
		}
	}
	return nil
}

func (h *handler) schemaFamily(ctx context.Context, tenant, id string) (c.SchemaFamily, error) {
	var out c.SchemaFamily
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(h.cfg.MetadataURL, "/")+"/internal/schemas/"+url.PathEscape(id)+"/family", nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+h.cfg.ServiceToken)
	req.Header.Set("X-Tenant-ID", tenant)
	res, err := h.client.Do(req)
	if err != nil {
		return out, problem(503, "metadata_unavailable", "无法读取当前类型族")
	}
	defer res.Body.Close()
	if res.StatusCode == 404 {
		return out, problem(404, "not_found", "当前类型不存在")
	}
	if res.StatusCode != 200 {
		return out, problem(503, "metadata_unavailable", "当前类型族不可读取")
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, c.MaxDataResponseBytes+1))
	if err != nil || len(raw) > c.MaxDataResponseBytes || json.Unmarshal(raw, &out) != nil || out.RootID != id || len(out.Definitions) < 1 || len(out.Definitions) > c.MaxSchemaFamily {
		return out, problem(503, "metadata_unavailable", "类型族响应不合法或超出预算")
	}
	seen := map[string]bool{}
	root := false
	for i := range out.Definitions {
		cur := &out.Definitions[i]
		d := cur.Definition
		if d.TenantID != tenant || d.Kind != c.KindSchema || d.Schema == nil || cur.Status != "active" || cur.ETag == "" || seen[d.ID] {
			return c.SchemaFamily{}, problem(503, "metadata_unavailable", "类型族响应不合法")
		}
		seen[d.ID] = true
		if d.ID == id {
			root = true
		} else {
			found := false
			for _, ancestor := range d.Schema.AncestorIDs {
				found = found || ancestor == id
			}
			if !found {
				return c.SchemaFamily{}, problem(503, "metadata_unavailable", "类型族包含无关模型")
			}
		}
		if err = validateInheritanceRuntime(d); err != nil {
			return c.SchemaFamily{}, err
		}
		cur.ETag = bareETag(cur.ETag)
		if err = h.hydrateEnums(ctx, cur); err != nil {
			return c.SchemaFamily{}, err
		}
	}
	if !root {
		return c.SchemaFamily{}, problem(503, "metadata_unavailable", "类型族缺少根模型")
	}
	sort.Slice(out.Definitions, func(i, j int) bool { return out.Definitions[i].Definition.ID < out.Definitions[j].Definition.ID })
	return out, nil
}

func familyVersion(f c.SchemaFamily) string {
	values := []any{}
	for _, d := range f.Definitions {
		values = append(values, []any{d.Definition.ID, d.ETag, c.EnumContextDigest(d.Definition)})
	}
	return digest(values)
}
