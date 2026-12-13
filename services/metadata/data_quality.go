package metadata

import (
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func canonicalQualityRules(schema *c.Schema, assignIDs bool) error {
	names := map[string]bool{}
	for i := range schema.QualityRules {
		rule := &schema.QualityRules[i]
		if rule.ID == "" && assignIDs {
			rule.ID = c.NewID()
		}
		rule.ID = strings.ToLower(rule.ID)
		name, key, err := normalizeName(rule.Name)
		if err != nil {
			return problem(422, "invalid_quality_rule", "数据质量规则名称不合法")
		}
		if names[key] {
			return problem(422, "invalid_quality_rule", "数据质量规则名称不能重复")
		}
		names[key], rule.Name = true, name
	}
	if err := c.ValidateQualityRules(schema, false); err != nil {
		return problem(422, "invalid_quality_rule", err.Error())
	}
	return nil
}
