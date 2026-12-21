package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/wuhy80/AgentForge-Ontology/contracts"
)

const (
	impactDefinitionBudget = 1000
	impactJSONBudget       = 1 << 20
	impactByteBudget       = 8 << 20
	impactEdgeBudget       = 4096
	impactResultBudget     = 200
)

type impactDefinition struct {
	d       contracts.Definition
	summary contracts.DefinitionDependencySummary
	refs    map[string][]string
}

// Each reason describes a logical reference, never a physical mapping or code.
func definitionReferenceReasons(d contracts.Definition) map[string][]string {
	refs := map[string][]string{}
	add := func(id, reason string) {
		if id == "" {
			return
		}
		for _, old := range refs[id] {
			if old == reason {
				return
			}
		}
		refs[id] = append(refs[id], reason)
	}
	props := func(items []contracts.Property) {
		for _, item := range items {
			add(item.EnumID, "enum")
		}
	}
	if d.Schema != nil {
		if d.Schema.BaseSchemaRef != nil {
			add(d.Schema.BaseSchemaRef.ID, "schema-base")
		}
		props(d.Schema.Properties)
		for _, field := range d.Schema.Properties {
			if field.Calculation != nil && field.Calculation.Expression.Relation != nil {
				for _, step := range field.Calculation.Expression.Relation.Steps() {
					add(step.LinkID, "relation-calculation")
				}
			}
		}
	}
	for _, id := range lifecycleFunctions(d) {
		add(id, "lifecycle-compute")
	}
	if d.Link != nil {
		add(d.Link.SourceSchemaID, "link-source")
		add(d.Link.TargetSchemaID, "link-target")
		add(d.Link.ContextSchemaID, "link-context")
	}
	for _, c := range []*contracts.Callable{d.Action, d.Function} {
		if c == nil {
			continue
		}
		props(c.Input)
		props(c.Output)
		for _, id := range c.TargetSchemaIDs {
			add(id, "action-target")
		}
		for _, item := range c.DataWrite {
			add(item.TargetID(), "data-write")
		}
		if c.RecordRead != nil {
			add(c.RecordRead.SchemaID, "record-read")
		}
		add(c.FunctionID, "implementation")
	}
	for id := range refs {
		sort.Strings(refs[id])
	}
	return refs
}

func (h *handler) impactAuthorized(ctx context.Context, p contracts.Principal, d impactDefinition) error {
	op := "definition.read"
	if d.summary.View == "draft" {
		op = "definition.edit"
	}
	return h.authorize(ctx, p, op, d.d.ID, d.d.Kind)
}

func impactForbidden(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.status == http.StatusForbidden
}

func impactBudgetError() error {
	return problem(422, "dependency_budget", "定义依赖查看超过当前预算，未返回部分结果")
}

// Inspect lengths before transferring JSON, within the same read-only snapshot.
// Otherwise Rows.Close could drain an unbounded result even after our byte limit
// was reached. No tenant write guard, Data call or migration occurs.
func (h *handler) impactSnapshot(ctx context.Context, tenant string) ([]impactDefinition, error) {
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := readImpactSnapshot(ctx, tx, tenant)
	if err != nil {
		return nil, err
	}
	return result, tx.Commit()
}

func readImpactSnapshot(ctx context.Context, tx *metadataTx, tenant string) ([]impactDefinition, error) {
	var count int
	var bytes, maxJSON int64
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(current_size+draft_size),0),COALESCE(MAX(GREATEST(current_size,draft_size)),0)
 FROM (SELECT COALESCE(OCTET_LENGTH(current_json),0) current_size,COALESCE(OCTET_LENGTH(draft_json),0) draft_size
 FROM af_meta_definitions WHERE tenant_id=? AND status<>'deleted' ORDER BY id LIMIT ?) sizes`, tenant, impactDefinitionBudget+1).Scan(&count, &bytes, &maxJSON)
	if err != nil {
		return nil, err
	}
	if count > impactDefinitionBudget || bytes > impactByteBudget || maxJSON > impactJSONBudget {
		return nil, impactBudgetError()
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,kind,status,current_json,current_digest,draft_json,draft_digest
 FROM af_meta_definitions WHERE tenant_id=? AND status<>'deleted' ORDER BY id LIMIT ?`, tenant, impactDefinitionBudget+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []impactDefinition{}
	edges := 0
	for rows.Next() {
		var id, status, currentETag, draftETag string
		var kind contracts.Kind
		var current, draft sql.NullString
		if err := rows.Scan(&id, &kind, &status, &current, &currentETag, &draft, &draftETag); err != nil {
			return nil, err
		}
		for _, item := range []struct {
			raw                sql.NullString
			etag, view, status string
		}{{current, currentETag, "current", status}, {draft, draftETag, "draft", "draft"}} {
			if !item.raw.Valid {
				continue
			}
			d, err := parseDefinition(item.raw)
			if err != nil {
				return nil, err
			}
			if d.ID != id || d.TenantID != tenant || d.Kind != kind {
				return nil, fmt.Errorf("inconsistent definition snapshot")
			}
			refs := definitionReferenceReasons(d)
			edges += len(refs)
			if edges > impactEdgeBudget {
				return nil, impactBudgetError()
			}
			result = append(result, impactDefinition{d: d, refs: refs, summary: contracts.DefinitionDependencySummary{
				ID: id, Kind: kind, Name: d.Name, CategoryID: d.CategoryID, GroupID: d.GroupID,
				View: item.view, Status: item.status, ETag: item.etag,
			}})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return result, nil
}

// Read only the identities already exposed by the report. Hidden references
// do not affect whether a visible report is rejected.
func (h *handler) verifyImpactViews(ctx context.Context, tenant string, visible []impactDefinition) error {
	expected := make(map[string]map[string]contracts.DefinitionDependencySummary, len(visible))
	args := []any{tenant}
	for _, item := range visible {
		summary := item.summary
		if expected[summary.ID] == nil {
			expected[summary.ID] = map[string]contracts.DefinitionDependencySummary{}
			args = append(args, summary.ID)
		}
		expected[summary.ID][summary.View] = summary
	}
	rows, err := h.db.QueryContext(ctx, `SELECT id,status,current_json IS NOT NULL,current_digest,draft_json IS NOT NULL,draft_digest
 FROM af_meta_definitions WHERE tenant_id=? AND id IN (?`+strings.Repeat(",?", len(args)-2)+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	changed := func() error {
		return problem(409, "dependency_context_changed", "依赖中的定义已变化，请重新读取")
	}
	for rows.Next() {
		var id, status, current, draft string
		var hasCurrent, hasDraft bool
		if err := rows.Scan(&id, &status, &hasCurrent, &current, &hasDraft, &draft); err != nil {
			return err
		}
		views := expected[id]
		if summary, ok := views["current"]; ok && (!hasCurrent || summary.ETag != current || summary.Status != status) {
			return changed()
		}
		if summary, ok := views["draft"]; ok && (!hasDraft || summary.ETag != draft) {
			return changed()
		}
		delete(expected, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(expected) != 0 {
		return changed()
	}
	return nil
}

func (h *handler) dependencyImpact(w http.ResponseWriter, r *http.Request, p contracts.Principal) error {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return problem(400, "invalid_query", "依赖查看查询参数格式不合法")
	}
	view := query.Get("view")
	if view == "" {
		view = "current"
	}
	if view != "current" && view != "draft" {
		return problem(400, "invalid_view", "view只能为current或draft")
	}
	for key, values := range query {
		if key != "view" || len(values) != 1 {
			return problem(400, "invalid_query", "依赖查看只接受单个view参数")
		}
	}
	var id string
	var kind contracts.Kind
	var present bool
	if err := h.db.QueryRowContext(r.Context(), `SELECT id,kind,CASE WHEN ?='draft' THEN draft_json IS NOT NULL ELSE current_json IS NOT NULL END FROM af_meta_definitions WHERE tenant_id=? AND id=?`, view, p.TenantID, r.PathValue("id")).Scan(&id, &kind, &present); err != nil {
		return err
	}
	root := impactDefinition{d: contracts.Definition{ID: id, Kind: kind}, summary: contracts.DefinitionDependencySummary{View: view}}
	if err := h.impactAuthorized(r.Context(), p, root); err != nil {
		if impactForbidden(err) {
			return sql.ErrNoRows
		}
		return err
	}
	if !present {
		return sql.ErrNoRows
	}
	definitions, err := h.impactSnapshot(r.Context(), p.TenantID)
	if err != nil {
		return err
	}
	found := false
	for _, d := range definitions {
		if d.d.ID == id && d.summary.View == view {
			root = d
			found = true
			break
		}
	}
	if !found {
		return problem(409, "dependency_context_changed", "定义已变化，请重新读取依赖")
	}
	result := contracts.DefinitionDependencyImpact{Scope: "direct-definition-references", Definition: root.summary, Dependencies: []contracts.DefinitionDependency{}, Dependents: []contracts.DefinitionDependency{}}
	visible := []impactDefinition{root}
	for _, d := range definitions {
		outgoing := root.refs[d.d.ID]
		incoming := d.refs[id]
		if (len(outgoing) == 0 || d.summary.View != "current") && len(incoming) == 0 {
			continue
		}
		if err := h.impactAuthorized(r.Context(), p, d); err != nil {
			if impactForbidden(err) {
				continue
			}
			return err
		}
		visible = append(visible, d)
		if len(outgoing) != 0 && d.summary.View == "current" {
			result.Dependencies = append(result.Dependencies, contracts.DefinitionDependency{Definition: d.summary, Reasons: outgoing})
		}
		if len(incoming) != 0 {
			result.Dependents = append(result.Dependents, contracts.DefinitionDependency{Definition: d.summary, Reasons: incoming})
		}
		if len(result.Dependencies) > impactResultBudget || len(result.Dependents) > impactResultBudget {
			return impactBudgetError()
		}
	}
	// A successful earlier decision is not a persistent grant. On revocation or
	// failed authorization, discard the entire report before writing any bytes.
	for _, d := range visible {
		if err := h.impactAuthorized(r.Context(), p, d); err != nil {
			if impactForbidden(err) {
				return problem(409, "dependency_context_changed", "依赖可见范围已变化，请重新读取")
			}
			return err
		}
	}
	if err := h.verifyImpactViews(r.Context(), p.TenantID, visible); err != nil {
		return err
	}
	writeJSON(w, 200, result)
	return nil
}
