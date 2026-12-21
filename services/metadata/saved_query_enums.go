package metadata

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

// Data has already written the proposed templates in an open transaction.
// A locking read sees the latest committed state or refuses a pending change.
func (h *handler) savedQueryEnumsHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !platform.EqualSecret(platform.Bearer(r), h.cfg.ServiceToken) {
		platform.WriteError(w, 401, "service_unauthenticated", "需要有效服务身份")
		return
	}
	tenant := r.Header.Get("X-Tenant-ID")
	var input c.SavedQueryEnumAdmission
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if tenant == "" || len(tenant) > 128 || decode(r, &input) != nil || len(input.EnumIDs) == 0 || len(input.EnumIDs) > c.MaxSavedQueryParameters*c.MaxSavedQueryReplacementBatch {
		platform.WriteError(w, 422, "invalid_enum_admission", "需要当前租户和有效的枚举标识集合")
		return
	}
	args := []any{tenant}
	wanted := make(map[string]bool, len(input.EnumIDs))
	for _, id := range input.EnumIDs {
		if len(id) != 36 || wanted[id] {
			platform.WriteError(w, 422, "invalid_enum_admission", "需要不重复的有效枚举标识")
			return
		}
		wanted[id] = true
		args = append(args, id)
	}
	err := h.db.WithTx(r.Context(), func(tx *metadataTx) error {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(input.EnumIDs)), ",")
		rows, err := tx.QueryContext(r.Context(), `SELECT id FROM af_meta_definitions
			WHERE tenant_id=? AND id IN (`+placeholders+`) AND kind='enum' AND status='active' FOR SHARE NOWAIT`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			delete(wanted, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(wanted) != 0 {
			return problem(409, "enum_unavailable", "保存查询引用的枚举已不可用")
		}
		return nil
	})
	if err != nil {
		var conflict *mysql.MySQLError
		if errors.As(err, &conflict) && conflict.Number == 3572 || hasSQLState(err, "55P03") {
			err = problem(409, "enum_admission_busy", "枚举正在变更，请稍后重试")
		}
		writeProblem(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
