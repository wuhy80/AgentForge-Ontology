package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (s *Store) FieldPolicyReferences(ctx context.Context, tx *sql.Tx, tenant, schemaID string, fields map[string]bool, lock bool) (map[string]bool, error) {
	query := "SELECT " + policyColumns + " FROM af_identity_tenants WHERE tenant_id=?"
	if lock {
		query += " FOR UPDATE"
	}
	policy, err := scanPolicy(tx.QueryRowContext(ctx, s.bind(query), tenant))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	found := make(map[string]bool)
	collectPolicyFields(policy.Current, schemaID, fields, found)
	if policy.Draft != nil {
		collectPolicyFields(*policy.Draft, schemaID, fields, found)
	}
	return found, nil
}

func collectPolicyFields(policy c.PermissionPolicy, schemaID string, fields, found map[string]bool) {
	mark := func(id string) {
		if id != "*" && fields[id] {
			found[id] = true
		}
	}
	for _, rule := range policy.Rules {
		if !strings.HasPrefix(rule.Operation, "instance.") {
			continue
		}
		direct := rule.ResourceID == schemaID
		if direct {
			for _, id := range rule.ReadFields {
				mark(id)
			}
			for _, id := range rule.WriteFields {
				mark(id)
			}
		}
		var visit func(*c.Expression)
		visit = func(expr *c.Expression) {
			if expr == nil {
				return
			}
			if direct {
				mark(expr.Field)
			}
			if ref := expr.ValueRef; ref != nil && ref.Source == "object" && ref.SchemaID == schemaID {
				mark(ref.FieldID)
				mark(ref.MatchFieldID)
			}
			for i := range expr.Args {
				visit(&expr.Args[i])
			}
		}
		visit(rule.RowFilter)
		visit(rule.NewRowFilter)
	}
}

// Policy mutations hold the same identity tenant row used by the publication
// precheck. After that check commits, the durable publication is visible here.
func (s *Store) checkPendingFieldRetirement(ctx context.Context, tx *sql.Tx, tenant string, policy c.PermissionPolicy) error {
	var operation, current, candidate string
	err := tx.QueryRowContext(ctx, s.bind(`SELECT p.id,d.current_json,p.candidate_json
 FROM af_meta_tenant_guards g
 JOIN af_meta_publications p ON p.tenant_id=g.tenant_id AND p.id=g.publication_id
 JOIN af_meta_definitions d ON d.tenant_id=p.tenant_id AND d.id=p.definition_id
 WHERE g.tenant_id=? AND d.kind='schema' AND d.current_json IS NOT NULL
 AND p.status IN ('preparing','prepare_failed')`), tenant).Scan(&operation, &current, &candidate)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var manifestSize int
	err = tx.QueryRowContext(ctx, s.bind("SELECT OCTET_LENGTH(manifest_json) FROM af_meta_schema_family_publications WHERE tenant_id=? AND operation_id=?"), tenant, operation).Scan(&manifestSize)
	if err == nil {
		if manifestSize < 1 || manifestSize > c.MaxDataRequestBytes {
			return problem(503, "policy_impact_unavailable", "无法确认正在发布的继承族字段")
		}
		var raw string
		if err = tx.QueryRowContext(ctx, s.bind("SELECT manifest_json FROM af_meta_schema_family_publications WHERE tenant_id=? AND operation_id=?"), tenant, operation).Scan(&raw); err != nil {
			return err
		}
		var manifest c.SchemaFamilyMigration
		if json.Unmarshal([]byte(raw), &manifest) != nil || c.ValidateSchemaFamilyMigration(manifest) != nil || manifest.OperationID != operation || manifest.Members[0].Definition.TenantID != tenant {
			return problem(503, "policy_impact_unavailable", "无法确认正在发布的继承族字段")
		}
		for _, member := range manifest.Members {
			if err = checkPendingSchemaFields(policy, member.Previous.Definition, member.Definition); err != nil {
				return err
			}
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var old, next c.Definition
	if json.Unmarshal([]byte(current), &old) != nil || json.Unmarshal([]byte(candidate), &next) != nil || old.Schema == nil || next.Schema == nil {
		return problem(503, "policy_impact_unavailable", "无法确认正在发布的字段")
	}
	return checkPendingSchemaFields(policy, old, next)
}

func checkPendingSchemaFields(policy c.PermissionPolicy, old, next c.Definition) error {
	retiring := make(map[string]bool)
	for _, field := range c.AffectedSchemaFields(old.Schema, next.Schema) {
		retiring[field.ID] = true
	}
	found := make(map[string]bool)
	collectPolicyFields(policy, next.ID, retiring, found)
	if len(found) != 0 {
		return problem(409, "field_retirement_in_progress", "策略引用了正在变更的字段，请调整策略或等待发布结束")
	}
	return nil
}
