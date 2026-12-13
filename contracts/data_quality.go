package contracts

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MaxDataQualityRules     = 20
	MaxDataQualityNameRunes = 64
	MaxDataQualityPage      = 100
	DefaultDataQualityPage  = 50
)

// DataQualityRule belongs to its current Schema. Assertion conditions must be
// true for a valid record; Enforce additionally checks new writes. Duplicate
// rules are read-only diagnostics; a NULL in any key excludes that record.
type DataQualityRule struct {
	ID        string      `json:"id"`
	Name      string      `json:"name"`
	Kind      string      `json:"kind"`
	Condition *Expression `json:"condition,omitempty"`
	FieldIDs  []string    `json:"fieldIds,omitempty"`
	Enforce   bool        `json:"enforce,omitempty"`
}

type DataQualityCatalog struct {
	SchemaID string            `json:"schemaId"`
	Rules    []DataQualityRule `json:"rules"`
	Fields   []Property        `json:"fields"`
}

type DataQualityCheckRequest struct {
	RuleIDs []string `json:"ruleIds,omitempty"`
	Limit   int      `json:"limit,omitempty"`
	Cursor  string   `json:"cursor,omitempty"`
}

type DataQualityIssue struct {
	Instance Instance `json:"instance"`
	RuleIDs  []string `json:"ruleIds"`
}

// Checked counts the scanned records in this page, including valid records.
// An empty Data with HasMore is a valid intermediate page, not a clean audit.
type DataQualityCheckResult struct {
	SchemaID   string             `json:"schemaId"`
	Rules      []DataQualityRule  `json:"rules"`
	Fields     []Property         `json:"fields"`
	Data       []DataQualityIssue `json:"data"`
	Checked    int                `json:"checked"`
	HasMore    bool               `json:"hasMore"`
	NextCursor string             `json:"nextCursor,omitempty"`
}

// QualityRuleFields validates one rule and returns its stable field bindings.
// Call ValidateQualityRules for the shared condition budget and identities.
func QualityRuleFields(schema *Schema, rule DataQualityRule, checkEnums bool) ([]string, error) {
	bad := errors.New("数据质量规则类型、条件或字段不合法")
	switch rule.Kind {
	case "assertion":
		if rule.Condition == nil || len(rule.FieldIDs) != 0 {
			return nil, bad
		}
		return scalarConditionFields(schema, []*Expression{rule.Condition}, checkEnums, true)
	case "duplicate":
		if rule.Condition != nil || rule.Enforce || len(rule.FieldIDs) < 1 || len(rule.FieldIDs) > 4 {
			return nil, bad
		}
		seen := map[string]bool{}
		for _, id := range rule.FieldIDs {
			if id == "" || seen[id] {
				return nil, bad
			}
			seen[id] = true
			if schema == nil {
				continue
			}
			found := false
			for _, field := range schema.Properties {
				if field.ID != id {
					continue
				}
				if field.Deprecated || field.Calculation != nil || field.FileKind != "" {
					return nil, bad
				}
				switch field.DataType {
				case "string", "uuid", "int64", "decimal", "boolean", "timestamp":
					found = true
				}
				break
			}
			if !found {
				return nil, bad
			}
		}
		return append([]string(nil), rule.FieldIDs...), nil
	default:
		return nil, bad
	}
}

// ValidateQualityRules checks the current Schema configuration without
// accessing business rows. All assertion trees share one 64-node budget.
func ValidateQualityRules(schema *Schema, checkEnums bool) error {
	if schema == nil || len(schema.QualityRules) == 0 {
		return nil
	}
	if len(schema.QualityRules) > MaxDataQualityRules {
		return errors.New("一个模型最多配置20条数据质量规则")
	}
	ids := map[string]bool{}
	names := []string{}
	roots := []*Expression{}
	for _, rule := range schema.QualityRules {
		if !sampleUUIDPattern.MatchString(rule.ID) || rule.ID != strings.ToLower(rule.ID) || ids[rule.ID] {
			return errors.New("数据质量规则须使用唯一的小写UUID")
		}
		ids[rule.ID] = true
		if rule.Name == "" || rule.Name != strings.TrimSpace(rule.Name) || utf8.RuneCountInString(rule.Name) > MaxDataQualityNameRunes || strings.IndexFunc(rule.Name, unicode.IsControl) >= 0 {
			return errors.New("数据质量规则名称须为1至64个字符且不含控制字符")
		}
		for _, name := range names {
			if strings.EqualFold(rule.Name, name) {
				return errors.New("数据质量规则名称不能重复")
			}
		}
		names = append(names, rule.Name)
		if _, err := QualityRuleFields(schema, rule, checkEnums); err != nil {
			return err
		}
		if rule.Kind == "assertion" {
			roots = append(roots, rule.Condition)
		}
	}
	if _, err := scalarConditionFields(schema, roots, checkEnums, true); err != nil {
		return errors.New("数据质量规则的条件、值或共享预算不合法")
	}
	return nil
}
