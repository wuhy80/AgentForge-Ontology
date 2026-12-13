package data

import (
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Each non-root node has exactly one incoming join. Scope by occurrence,
// including when the same Link is traversed twice or in reverse.
func rowEdgeProperty(node c.RowQueryNode, field c.LinkProperty) c.Property {
	p := c.Property{ID: "e" + node.ID + "." + field.ID, Name: node.Alias + ".关系." + field.Name, DataType: field.DataType, Nullable: true, ReadOnly: true}
	if field.DataType == "decimal" {
		p.Precision, p.Scale = 38, 12
	}
	return p
}

func rowEdgeProperties(plan *rowQueryPlan) []c.Property {
	var fields []c.Property
	for _, edge := range plan.edges {
		link := edge.current.Definition.Link
		if link == nil || len(link.Properties) == 0 || link.StorageBinding == nil || link.StorageBinding.Mode != "managed" {
			continue
		}
		node := rowNodeByID(plan, edge.join.To)
		for _, field := range link.Properties {
			if !edge.decision.LinkPropertyScope && len(edge.decision.ReadFields) == 0 || edgeFieldAllowed(edge.decision.ReadFields, field.ID) {
				fields = append(fields, rowEdgeProperty(node.node, field))
			}
		}
	}
	return fields
}

func rowEdgeColumn(field c.Property, comparison bool) (string, error) {
	alias, id, _ := strings.Cut(field.ID, ".")
	if len(alias) != 3 || !strings.HasPrefix(alias, "en") || alias[2] < '1' || alias[2] > '4' || !uuidPattern.MatchString(id) {
		return "", problem(422, "unknown_field", "无效的关系属性标识")
	}
	value := "JSON_UNQUOTE(JSON_EXTRACT(" + quote(alias) + ".`edge_values`, '$.\"" + id + "\"'))"
	switch field.DataType {
	case "boolean":
		return "(" + value + "='true')", nil
	case "string":
		if comparison {
			return "BINARY " + value, nil
		}
	case "int64":
		if comparison {
			return "CAST(" + value + " AS SIGNED)", nil
		}
	case "decimal":
		if comparison {
			return "CAST(" + value + " AS DECIMAL(38,12))", nil
		}
	default:
		return "", problem(422, "unknown_field", "关系属性类型不支持")
	}
	return value, nil
}
