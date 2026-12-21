package data

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Match only definition bindings. The list and impact queries each bind one ID.
func (h *handler) savedQueryDefinitionMatch() string {
	if h.cfg.Engine.Capabilities().Driver == "postgresql" {
		return `jsonb_path_match(template_json::jsonb,
			'$.query.from.schemaId == $id ||
			 $.query.relation.linkId == $id ||
			 $.query.relation.neighborSchemaId == $id ||
			 $.query.rows.nodes[*].schemaId == $id ||
			 $.query.rows.joins[*].linkId == $id ||
			 $.parameters[*].enumId == $id',
			jsonb_build_object('id', ?::text))`
	}
	return `JSON_CONTAINS(JSON_EXTRACT(template_json,
 '$.query.from.schemaId', '$.query.relation.linkId', '$.query.relation.neighborSchemaId', '$.query.rows.nodes[*].schemaId',
 '$.query.rows.joins[*].linkId', '$.parameters[*].enumId'), JSON_QUOTE(?))`
}

const savedQueryImpactBudget = 200

func (h *handler) savedQueryImpactHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tenant, err := h.internalTenant(r)
	if err != nil {
		writeError(w, err)
		return
	}
	id := r.PathValue("id")
	if !uuidPattern.MatchString(id) || r.URL.RawQuery != "" {
		writeError(w, problem(422, "invalid_definition_id", "需要有效的定义 ID，且不接受查询参数"))
		return
	}
	var out c.SavedQueryDefinitionImpact
	if r.Header.Get("X-Ontology-Enum-Admission") == "final" {
		err = h.cfg.Engine.WithTx(r.Context(), func(tx *sql.Tx) error {
			var checkErr error
			out, checkErr = h.savedQueryImpact(r.Context(), tx, tenant, id, true)
			return checkErr
		})
	} else {
		out, err = h.savedQueryImpact(r.Context(), h.cfg.Engine.DB(), tenant, id, false)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type savedQueryImpactReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (h *handler) savedQueryImpact(ctx context.Context, db savedQueryImpactReader, tenant, id string, finalEnum bool) (c.SavedQueryDefinitionImpact, error) {
	var scanned int
	out := c.SavedQueryDefinitionImpact{EnumAdmissionChecked: finalEnum}
	lock := ""
	if finalEnum {
		// A writer can already hold a template row while waiting for the
		// Enum row held by Metadata. Never wait in the opposite direction.
		lock = " FOR SHARE NOWAIT"
	}
	postgres := h.cfg.Engine.Capabilities().Driver == "postgresql"
	match := h.savedQueryDefinitionMatch()
	referenced := "COALESCE(MAX(" + match + "),0)"
	if postgres {
		referenced = "COALESCE(BOOL_OR(" + match + "),FALSE)"
	}
	// Keep the limit and row locks inside the aggregate. An over-budget sample
	// can prove presence, but cannot certify absence.
	query := `SELECT COUNT(*),` + referenced + `
 FROM (SELECT template_json FROM af_data_saved_queries WHERE tenant_id=?
 ORDER BY user_id,id LIMIT ?` + lock + `) AS templates`
	err := db.QueryRowContext(ctx, h.platformBind(query), id, tenant, savedQueryImpactBudget+1).Scan(&scanned, &out.Referenced)
	if err != nil {
		var conflict *mysql.MySQLError
		if finalEnum && ((postgres && postgresErrorCode(err) == "55P03") ||
			(!postgres && errors.As(err, &conflict) && conflict.Number == 3572)) {
			return out, problem(409, "saved_query_admission_busy", "保存查询正在变更，请稍后重试")
		}
		return out, err
	}
	if !out.Referenced && scanned > savedQueryImpactBudget {
		return out, problem(422, "saved_query_impact_budget", "租户保存查询超过影响检查预算")
	}
	return out, nil
}

func savedQueryEnumIDs(parameters []c.SavedQueryParameter) []string {
	var ids []string
	for _, p := range parameters {
		if p.EnumID != "" {
			ids = append(ids, p.EnumID)
		}
	}
	return ids
}

// Called after the template writes and before committing their transaction.
func (h *handler) confirmSavedQueryEnums(ctx context.Context, tenant string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	body, err := json.Marshal(c.SavedQueryEnumAdmission{EnumIDs: slices.Compact(ids)})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(h.cfg.MetadataURL, "/")+"/internal/metadata/saved-query-enums", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+h.cfg.ServiceToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", tenant)
	client := *h.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusNoContent:
			return nil
		case http.StatusConflict:
			var failure c.Error
			if json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&failure) == nil {
				switch failure.Code {
				case "enum_admission_busy":
					return problem(409, failure.Code, "枚举正在变更，请稍后重试")
				case "enum_unavailable":
					return problem(409, failure.Code, "保存查询引用的枚举已不可用")
				}
			}
		}
	}
	return problem(503, "enum_admission_unavailable", "无法复核保存查询引用的枚举")
}

func savedQueryUsesField(q *c.QuerySpec, schemaID, fieldID string) bool {
	if q.Relation != nil && q.Relation.NeighborSchemaID == schemaID {
		found := false
		walkSavedPredicate(q.Relation.Where, func(field *string) { found = found || *field == fieldID })
		if found {
			return true
		}
	}
	references := []string{}
	if q.Rows == nil {
		if q.From.SchemaID == schemaID {
			references = append(references, fieldID)
		}
	} else {
		for _, node := range q.Rows.Nodes {
			if node.SchemaID == schemaID {
				references = append(references, node.ID+"."+fieldID)
			}
		}
	}
	if len(references) == 0 {
		return false
	}
	found := false
	walkSavedQueryFields(q, func(field *string) {
		found = found || slices.Contains(references, *field)
	})
	return found
}
