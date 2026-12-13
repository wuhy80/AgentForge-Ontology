package contracts

import (
	"fmt"
	"regexp"
)

var definitionUUID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

type Calculation struct {
	Strategy   string                `json:"strategy"`
	Expression CalculationExpression `json:"expression"`
}

type CalculationRelation struct {
	LinkID           string      `json:"linkId"`
	Direction        string      `json:"direction"`
	NeighborSchemaID string      `json:"neighborSchemaId"`
	FieldID          string      `json:"fieldId,omitempty"`
	Where            *Expression `json:"where,omitempty"`
}

type CalculationExpression struct {
	Relation *CalculationRelation `json:"relation,omitempty"`
	Op       string               `json:"op"`
	Args     []CalculationField   `json:"args"`
}

type CalculationField struct {
	FieldID string `json:"fieldId"`
}

// ValidateCalculations checks local arithmetic and single-hop aggregate declarations.
func ValidateCalculations(s *Schema) error {
	var fields map[string]Property
	relations := 0
	for _, p := range s.Properties {
		if p.Calculation == nil {
			continue
		}
		if fields == nil {
			fields = make(map[string]Property, len(s.Properties))
			for _, property := range s.Properties {
				fields[property.ID] = property
			}
		}
		f := p.Calculation
		if s.Mode != "schema_2_db" || s.StorageLayout != "single" || s.StorageBinding != nil ||
			(f.Strategy != "virtual" && f.Strategy != "stored_sync") || !p.ReadOnly || !p.Nullable || p.Required || p.DataType != "decimal" ||
			p.Precision < 1 || p.Precision > 38 || p.Scale < 0 || p.Scale > 30 || p.Scale > p.Precision ||
			len(p.Default) != 0 || p.EnumID != "" || p.FileKind != "" || p.Mapping != nil {
			return fmt.Errorf("计算属性仅支持平台托管单表的可空只读 decimal 字段")
		}
		if relation := f.Expression.Relation; relation != nil {
			relations++
			if relations > 8 || f.Strategy != "virtual" || len(f.Expression.Args) != 0 ||
				!definitionUUID.MatchString(relation.LinkID) || !definitionUUID.MatchString(relation.NeighborSchemaID) ||
				(relation.Direction != "out" && relation.Direction != "in") ||
				!(f.Expression.Op == "count" && relation.FieldID == "" || numericAggregate(f.Expression.Op) && relation.FieldID != "" && len(relation.FieldID) <= 128) {
				return fmt.Errorf("每个模型最多8个单跳虚拟汇总，需要有效关系、方向和对端模型，数值汇总还需要输入字段")
			}
			if _, err := CalculationConditionFields(nil, relation.Where, false); err != nil {
				return fmt.Errorf("关联汇总条件须使用有界的固定值标量表达式")
			}
			continue
		}
		if len(f.Expression.Args) != 2 || (f.Expression.Op != "add" && f.Expression.Op != "subtract" && f.Expression.Op != "multiply") {
			return fmt.Errorf("计算属性须选择两个字段和加、减或乘")
		}
		for _, arg := range f.Expression.Args {
			source, ok := fields[arg.FieldID]
			if !ok || source.Calculation != nil || (source.DataType != "int64" && source.DataType != "decimal") {
				return fmt.Errorf("计算属性仅可引用同一模型的已存储数值字段")
			}
		}
	}
	if fields == nil {
		return nil
	}
	for _, index := range s.Indexes {
		for _, id := range index.FieldIDs {
			if fields[id].Calculation != nil {
				return fmt.Errorf("计算属性不可建立索引")
			}
		}
	}
	return nil
}

func numericAggregate(op string) bool {
	return op == "sum" || op == "avg" || op == "min" || op == "max"
}

// CalculationConditionFields validates a single-hop aggregate's optional
// predicate. A nil schema validates its shape before Metadata resolves the
// neighbor; a non-nil schema additionally checks stored fields and scalar types.
func CalculationConditionFields(schema *Schema, where *Expression, checkEnums bool) ([]string, error) {
	if where == nil {
		return nil, nil
	}
	return scalarConditionFields(schema, []*Expression{where}, checkEnums, true)
}
