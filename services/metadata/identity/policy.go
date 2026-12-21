package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/internal/tenantguard"
)

func (s *Store) policyRecord(ctx context.Context, tx *sql.Tx, tenant string) (contracts.PolicyRecord, error) {
	record, err := scanPolicy(tx.QueryRowContext(ctx, s.bind("SELECT "+policyColumns+" FROM af_identity_tenants WHERE tenant_id=?"), tenant))
	record.CanDiscardDraft = record.Draft != nil
	return record, err
}

// HasCallablePolicyReference shares the lifecycle transaction so a policy save
// or publish cannot race the final check. Policy mutations lock the tenant row.
func (s *Store) HasCallablePolicyReference(ctx context.Context, tx *sql.Tx, tenant, id string, kind contracts.Kind, lock bool) (bool, error) {
	return s.hasDefinitionPolicyReference(ctx, tx, tenant, id, kind, lock, false)
}

// HasDeletionPolicyReference also checks grants that retain management access
// while a definition is disabled.
func (s *Store) HasDeletionPolicyReference(ctx context.Context, tx *sql.Tx, tenant, id string, kind contracts.Kind, lock bool) (bool, error) {
	return s.hasDefinitionPolicyReference(ctx, tx, tenant, id, kind, lock, true)
}

func (s *Store) hasDefinitionPolicyReference(ctx context.Context, tx *sql.Tx, tenant, id string, kind contracts.Kind, lock, includeManagement bool) (bool, error) {
	query := "SELECT " + policyColumns + " FROM af_identity_tenants WHERE tenant_id=?"
	if lock {
		query += " FOR UPDATE"
	}
	policy, err := scanPolicy(tx.QueryRowContext(ctx, s.bind(query), tenant))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	operation := string(kind) + ".invoke"
	hasReference := func(rules []contracts.PermissionRule) bool {
		for _, rule := range rules {
			if rule.ResourceID == id && (rule.Operation == operation ||
				includeManagement && strings.HasPrefix(rule.Operation, "definition.") ||
				kind == contracts.KindLink && strings.HasPrefix(rule.Operation, "link.") ||
				kind == contracts.KindSchema && strings.HasPrefix(rule.Operation, "instance.")) {
				return true
			}
			if kind == contracts.KindSchema && (policyReferencesSchema(rule.RowFilter, id) || policyReferencesSchema(rule.NewRowFilter, id)) {
				return true
			}
		}
		return false
	}
	return hasReference(policy.Current.Rules) || policy.Draft != nil && hasReference(policy.Draft.Rules), nil
}

func policyReferencesSchema(expression *contracts.Expression, id string) bool {
	if expression == nil {
		return false
	}
	if ref := expression.ValueRef; ref != nil && ref.Source == "object" && ref.SchemaID == id {
		return true
	}
	for i := range expression.Args {
		if policyReferencesSchema(&expression.Args[i], id) {
			return true
		}
	}
	return false
}

func (s *Store) getPolicy(w http.ResponseWriter, r *http.Request) error {
	var result contracts.PolicyRecord
	err := s.adminRead(r, func(tx *sql.Tx, actor contracts.User) error {
		var err error
		result, err = s.policyRecord(r.Context(), tx, actor.TenantID)
		return err
	})
	if err != nil {
		return err
	}
	w.Header().Set("ETag", `"`+result.ETag+`"`)
	writeJSON(w, 200, result)
	return nil
}

func (s *Store) savePolicy(w http.ResponseWriter, r *http.Request) error {
	var input contracts.PermissionPolicy
	if err := decode(r, &input); err != nil {
		return err
	}
	for i := range input.Rules {
		if input.Rules[i].ID == "" {
			input.Rules[i].ID = contracts.NewID()
		}
	}
	var result contracts.PolicyRecord
	err := s.policyMutation(r, func(tx *sql.Tx, actor contracts.User) error {
		old, err := s.policyRecord(r.Context(), tx, actor.TenantID)
		if err != nil {
			return err
		}
		if err := match(r, old.ETag); err != nil {
			return err
		}
		if err := s.validatePolicy(r.Context(), tx, actor.TenantID, input); err != nil {
			return err
		}
		if err := s.checkPendingFieldRetirement(r.Context(), tx, actor.TenantID, input); err != nil {
			return err
		}
		etag, err := randomToken()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(r.Context(), s.bind("UPDATE af_identity_tenants SET draft_policy=?,policy_etag=? WHERE tenant_id=?"), marshal(input), etag, actor.TenantID); err != nil {
			return err
		}
		if err := s.audit(r.Context(), tx, actor.TenantID, actor.ID, "policy.save_draft", actor.TenantID); err != nil {
			return err
		}
		result, err = s.policyRecord(r.Context(), tx, actor.TenantID)
		return err
	})
	if err != nil {
		return err
	}
	w.Header().Set("ETag", `"`+result.ETag+`"`)
	writeJSON(w, 200, result)
	return nil
}

func (s *Store) discardPolicyDraft(w http.ResponseWriter, r *http.Request) error {
	var result contracts.PolicyRecord
	err := s.mutation(r, true, func(tx *sql.Tx, actor contracts.User) error {
		old, err := s.policyRecord(r.Context(), tx, actor.TenantID)
		if err != nil {
			return err
		}
		if err := match(r, old.ETag); err != nil {
			return err
		}
		if old.Draft == nil {
			return problem(404, "draft_missing", "没有可放弃的策略草稿")
		}
		etag, err := randomToken()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(r.Context(), s.bind("UPDATE af_identity_tenants SET draft_policy=NULL,policy_etag=? WHERE tenant_id=?"), etag, actor.TenantID); err != nil {
			return err
		}
		if err := s.audit(r.Context(), tx, actor.TenantID, actor.ID, "policy.discard_draft", actor.TenantID); err != nil {
			return err
		}
		result = old
		result.Draft, result.CanDiscardDraft, result.ETag = nil, false, etag
		return nil
	})
	if err != nil {
		return err
	}
	w.Header().Set("ETag", `"`+result.ETag+`"`)
	writeJSON(w, 200, result)
	return nil
}

func (s *Store) publishPolicy(w http.ResponseWriter, r *http.Request) error {
	var result contracts.PolicyRecord
	err := s.policyMutation(r, func(tx *sql.Tx, actor contracts.User) error {
		old, err := s.policyRecord(r.Context(), tx, actor.TenantID)
		if err != nil {
			return err
		}
		if err := match(r, old.ETag); err != nil {
			return err
		}
		if old.Draft == nil {
			result = old
			return nil
		}
		if err := s.validatePolicy(r.Context(), tx, actor.TenantID, *old.Draft); err != nil {
			return err
		}
		if err := s.checkPendingFieldRetirement(r.Context(), tx, actor.TenantID, *old.Draft); err != nil {
			return err
		}
		etag, err := randomToken()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(r.Context(), s.bind("UPDATE af_identity_tenants SET current_policy=?,draft_policy=NULL,policy_etag=?,authorization_state=? WHERE tenant_id=?"), marshal(*old.Draft), etag, etag, actor.TenantID); err != nil {
			return err
		}
		if err := s.audit(r.Context(), tx, actor.TenantID, actor.ID, "policy.publish", actor.TenantID); err != nil {
			return err
		}
		result, err = s.policyRecord(r.Context(), tx, actor.TenantID)
		return err
	})
	if err != nil {
		return err
	}
	w.Header().Set("ETag", `"`+result.ETag+`"`)
	writeJSON(w, 200, result)
	return nil
}

// A lifecycle request can be draining Data writes that still need a session
// or permission check. Wait for its definition guard before locking identity
// or opening the read snapshot used to validate the policy's resources.
func (s *Store) policyMutation(r *http.Request, fn func(*sql.Tx, contracts.User) error) error {
	lock := tenantguard.Lock
	if s.postgres {
		lock = tenantguard.LockPostgreSQL
	}
	return s.mutationAfter(r, true, lock, fn)
}

func (s *Store) simulate(w http.ResponseWriter, r *http.Request) error {
	var input contracts.SimulationRequest
	if err := decode(r, &input); err != nil {
		return err
	}
	var runtime contracts.RuntimePolicy
	var principal contracts.Principal
	var subject permissionSubject
	err := s.mutation(r, true, func(tx *sql.Tx, actor contracts.User) error {
		user, err := scanUser(tx.QueryRowContext(r.Context(), s.bind("SELECT "+userColumns+" FROM af_identity_users WHERE tenant_id=? AND id=?"), actor.TenantID, input.UserID))
		if err != nil {
			return err
		}
		principal = contracts.Principal{TenantID: actor.TenantID, Subject: user.ID, ExpiresAt: time.Now().Add(time.Minute).Unix()}
		policy, err := s.policyRecord(r.Context(), tx, actor.TenantID)
		if err != nil {
			return err
		}
		candidate := policy.Current
		if input.Draft {
			if policy.Draft == nil {
				return problem(422, "draft_missing", "没有可模拟的策略草稿")
			}
			candidate = *policy.Draft
		}
		if err := s.validatePolicy(r.Context(), tx, actor.TenantID, candidate); err != nil {
			return err
		}
		runtime = contracts.RuntimePolicy{State: policy.State, Rules: []contracts.PermissionRule{}}
		if user.Enabled {
			ids, err := s.effectiveRoleIDs(r.Context(), tx, user)
			if err != nil {
				return err
			}
			active := map[string]bool{}
			for _, id := range ids {
				active[id] = true
			}
			for _, rule := range candidate.Rules {
				if active[rule.RoleID] {
					runtime.Rules = append(runtime.Rules, rule)
				}
			}
			subject, err = s.permissionSubjectFor(r.Context(), tx, user, ids, &runtime, input.Request)
			if err != nil {
				return err
			}
		}
		return s.audit(r.Context(), tx, actor.TenantID, actor.ID, "policy.simulate", user.ID)
	})
	if err != nil {
		return err
	}
	resolved, protected, err := s.resolvePermissionContext(r.Context(), runtime, subject, input.Request)
	if err != nil {
		return err
	}
	decision, err := platform.EvaluateRuntimePolicy(r.Context(), s.OPA, &resolved, principal, input.Request)
	if err != nil {
		return err
	}
	reason := "没有匹配的允许规则，或命中显式拒绝"
	if decision.Allow {
		reason = "匹配当前角色授权；行条件仍需在实际数据访问时校验"
	}
	if protected {
		decision.RowFilter, decision.NewRowFilter = nil, nil
		decision.ContextDigest, decision.ContextSchemaIDs = "", nil
	}
	writeJSON(w, 200, contracts.SimulationResult{Decision: decision, Reason: reason, ContextProtected: protected})
	return nil
}

func (s *Store) validatePolicy(ctx context.Context, tx *sql.Tx, tenant string, policy contracts.PermissionPolicy) error {
	if err := platform.ValidatePermissionPolicy(policy); err != nil {
		return err
	}
	roles := map[string]bool{}
	schemas := map[string]*contracts.Schema{}
	for _, rule := range policy.Rules {
		if !roles[rule.RoleID] {
			if _, err := s.roleIDs(ctx, tx, tenant, []string{rule.RoleID}); err != nil {
				return err
			}
			roles[rule.RoleID] = true
		}
		instance := strings.HasPrefix(rule.Operation, "instance.")
		if !instance && (rule.RowFilter != nil || rule.NewRowFilter != nil) {
			return problem(422, "unsupported_policy", "定义、组织与关系管理不支持行条件")
		}
		if rule.ResourceID == "*" {
			if rule.RowFilter != nil || rule.NewRowFilter != nil || !wildcardFields(rule.ReadFields) || !wildcardFields(rule.WriteFields) {
				return problem(422, "unsupported_policy", "通配资源只支持全部或空字段集合，不能声明行条件")
			}
			continue
		}
		if !instance {
			if strings.HasPrefix(rule.Operation, "link.") || rule.Operation == "function.invoke" || rule.Operation == "action.invoke" {
				if strings.HasPrefix(rule.Operation, "link.") && (rule.LinkPropertyScope || !wildcardFields(rule.ReadFields) || !wildcardFields(rule.WriteFields)) {
					var raw string
					err := tx.QueryRowContext(ctx, s.bind("SELECT current_json FROM af_meta_definitions WHERE tenant_id=? AND id=? AND kind='link' AND status='active' AND current_json IS NOT NULL"), tenant, rule.ResourceID).Scan(&raw)
					if err == sql.ErrNoRows {
						return problem(422, "invalid_policy_resource", "属性授权需要同租户的已生效关系")
					}
					if err != nil {
						return err
					}
					var d contracts.Definition
					if json.Unmarshal([]byte(raw), &d) != nil || d.Link == nil || d.ID != rule.ResourceID || d.TenantID != tenant || contracts.ValidateLinkProperties(d.Link) != nil {
						return problem(422, "invalid_policy_resource", "关系定义不可用")
					}
					ids := map[string]bool{"*": true}
					for _, field := range d.Link.Properties {
						ids[field.ID] = true
					}
					for _, fields := range [][]string{rule.ReadFields, rule.WriteFields} {
						for _, id := range fields {
							if !ids[id] {
								return problem(422, "invalid_policy_field", "关系属性不属于当前关系")
							}
						}
					}
					continue
				}
				kind := "link"
				if rule.Operation == "function.invoke" {
					kind = "function"
				} else if rule.Operation == "action.invoke" {
					kind = "action"
				}
				var count int
				present := "status='active' AND current_json IS NOT NULL"
				if kind == "function" || kind == "action" {
					present = "((status='active' AND current_json IS NOT NULL) OR (status IN ('draft','active') AND draft_json IS NOT NULL))"
				}
				if err := tx.QueryRowContext(ctx, s.bind("SELECT COUNT(*) FROM af_meta_definitions WHERE tenant_id=? AND id=? AND kind=? AND "+present), tenant, rule.ResourceID, kind).Scan(&count); err != nil {
					return err
				}
				if count != 1 {
					return problem(422, "invalid_policy_resource", "关系授权须绑定当前租户已生效Link；调用授权须绑定同租户已有当前态或草稿的对应类型定义")
				}
				continue
			}
			var count int
			table := "af_meta_definitions"
			if strings.HasPrefix(rule.Operation, "organization.") {
				table = "af_meta_organizations"
			}
			query := "SELECT COUNT(*) FROM " + table + " WHERE tenant_id=? AND id=?"
			if table == "af_meta_definitions" {
				query += " AND status<>'deleted'"
			}
			if err := tx.QueryRowContext(ctx, s.bind(query), tenant, rule.ResourceID).Scan(&count); err != nil {
				return err
			}
			if count != 1 {
				return problem(422, "invalid_policy_resource", "授权资源必须属于当前租户")
			}
			if !wildcardFields(rule.ReadFields) || !wildcardFields(rule.WriteFields) {
				return problem(422, "unsupported_policy", "定义与组织授权以完整对象为单位，不支持属性投影")
			}
			continue
		}
		schema, exists := schemas[rule.ResourceID]
		if !exists {
			var raw string
			if err := tx.QueryRowContext(ctx, s.bind("SELECT current_json FROM af_meta_definitions WHERE tenant_id=? AND id=? AND kind='schema' AND status='active' AND current_json IS NOT NULL"), tenant, rule.ResourceID).Scan(&raw); err != nil {
				if err == sql.ErrNoRows {
					return problem(422, "invalid_policy_resource", "数据授权必须绑定当前租户已生效的对象模型")
				}
				return err
			}
			var definition contracts.Definition
			if err := json.Unmarshal([]byte(raw), &definition); err != nil {
				return err
			}
			schema = definition.Schema
			if schema == nil {
				return problem(422, "invalid_policy_resource", "授权目标不是对象模型")
			}
			schemas[rule.ResourceID] = schema
		}
		fields := map[string]contracts.Property{}
		for _, field := range schema.Properties {
			fields[field.ID] = field
		}
		for _, list := range [][]string{rule.ReadFields, rule.WriteFields} {
			for _, id := range list {
				if id != "*" {
					if _, ok := fields[id]; !ok {
						return problem(422, "invalid_policy_field", "权限字段必须使用目标模型的当前属性绑定")
					}
				}
			}
		}
		for _, expression := range []*contracts.Expression{rule.RowFilter, rule.NewRowFilter} {
			if err := validateCondition(expression, fields); err != nil {
				return err
			}
			if err := s.validateObjectReferences(ctx, tx, tenant, expression, fields); err != nil {
				return err
			}
		}
		if rule.NewRowFilter != nil && rule.Operation != "instance.create" && rule.Operation != "instance.patch" && rule.Operation != "instance.upsert" && rule.Operation != "instance.upsert.overwrite" {
			return problem(422, "unsupported_policy", "只有创建、修改和upsert操作可声明新值条件")
		}
	}
	return nil
}

func wildcardFields(fields []string) bool {
	return len(fields) == 0 || len(fields) == 1 && fields[0] == "*"
}

func validateCondition(expression *contracts.Expression, fields map[string]contracts.Property) error {
	if expression == nil {
		return nil
	}
	if expression.Op == "and" || expression.Op == "or" || expression.Op == "not" {
		for i := range expression.Args {
			if err := validateCondition(&expression.Args[i], fields); err != nil {
				return err
			}
		}
		return nil
	}
	field, ok := fields[expression.Field]
	if !ok || field.Calculation != nil {
		return problem(422, "invalid_policy_field", "行条件必须绑定当前模型的存储属性")
	}
	if expression.Op == "isNull" || expression.Op == "isNotNull" {
		return nil
	}
	if expression.Op == "startsWith" && field.DataType != "string" && field.DataType != "text" && field.DataType != "longtext" {
		return problem(422, "invalid_policy_type", "前缀条件仅适用于文本")
	}
	if field.DataType == "boolean" && expression.Op != "eq" && expression.Op != "ne" && expression.Op != "in" && expression.Op != "notIn" {
		return problem(422, "invalid_policy_type", "布尔条件不支持大小比较")
	}
	if expression.ValueRef != nil {
		return validateUserReference(field, *expression.ValueRef)
	}
	values := []json.RawMessage{expression.Value}
	if expression.Op == "in" || expression.Op == "notIn" {
		// RawMessage.UnmarshalJSON may reuse its destination buffer. Do not
		// seed that buffer with the original complete array: decoding its first
		// element would then overwrite the policy operand being validated.
		values = nil
		if json.Unmarshal(expression.Value, &values) != nil {
			return problem(422, "invalid_policy_type", "集合条件必须是同类型值列表")
		}
	}
	for _, value := range values {
		if err := validateValue(field, value); err != nil {
			return err
		}
	}
	return nil
}

var uuidValue = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var decimalValue = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)

func validateValue(field contracts.Property, raw json.RawMessage) error {
	bad := func() error {
		return problem(422, "invalid_policy_type", "行条件值与属性类型或范围不匹配")
	}
	if string(raw) == "null" {
		return bad()
	}
	if field.DataType == "boolean" {
		var value bool
		if json.Unmarshal(raw, &value) != nil {
			return bad()
		}
		return nil
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return bad()
	}
	switch field.DataType {
	case "string":
		if len([]rune(value)) > 255 {
			return bad()
		}
	case "text":
		if len(value) > contracts.MaxTextBytes {
			return bad()
		}
	case "longtext":
		if len(value) > contracts.MaxLongTextBytes {
			return bad()
		}
	case "uuid":
		if !uuidValue.MatchString(value) {
			return bad()
		}
	case "int64":
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil || strconv.FormatInt(parsed, 10) != value {
			return bad()
		}
	case "decimal":
		if !decimalValue.MatchString(value) {
			return bad()
		}
		parts := strings.Split(strings.TrimPrefix(value, "-"), ".")
		fraction := 0
		if len(parts) == 2 {
			fraction = len(parts[1])
		}
		if len(strings.TrimLeft(parts[0], "0")) > field.Precision-field.Scale || fraction > field.Scale {
			return bad()
		}
	case "timestamp":
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil || parsed.Nanosecond()%1000 != 0 || parsed.UTC().Year() < 1000 || parsed.UTC().Year() > 9999 {
			return bad()
		}
	default:
		return bad()
	}
	return nil
}
