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
	LinkID           string                    `json:"linkId,omitempty"`
	Direction        string                    `json:"direction,omitempty"`
	NeighborSchemaID string                    `json:"neighborSchemaId,omitempty"`
	FieldID          string                    `json:"fieldId,omitempty"`
	Where            *Expression               `json:"where,omitempty"`
	Path             []CalculationRelationStep `json:"path,omitempty"`
}

const MaxCalculationRelationHops = 4

// Path replaces the legacy single-hop locator. Its field operand belongs to
// the final endpoint, while each step's Where is evaluated at that endpoint.
type CalculationRelationStep struct {
	LinkID           string      `json:"linkId"`
	Direction        string      `json:"direction"`
	NeighborSchemaID string      `json:"neighborSchemaId"`
	Where            *Expression `json:"where,omitempty"`
}

// Steps presents both supported encodings uniformly. ValidateCalculations
// rejects a mixture of the legacy locator and a full path before using it.
func (r CalculationRelation) Steps() []CalculationRelationStep {
	if r.Path != nil {
		return r.Path
	}
	return []CalculationRelationStep{{LinkID: r.LinkID, Direction: r.Direction, NeighborSchemaID: r.NeighborSchemaID, Where: r.Where}}
}

type CalculationExpression struct {
	Relation *CalculationRelation `json:"relation,omitempty"`
	Op       string               `json:"op"`
	Args     []CalculationField   `json:"args"`
}

type CalculationField struct {
	FieldID string `json:"fieldId"`
}

// ValidateCalculations checks local arithmetic and bounded relation aggregates.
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
				!(f.Expression.Op == "count" && relation.FieldID == "" || numericAggregate(f.Expression.Op) && relation.FieldID != "" && len(relation.FieldID) <= 128) {
				return fmt.Errorf("每个模型最多8个关系虚拟汇总，计数无需输入字段，数值汇总需要输入字段")
			}
			if err := relation.ValidatePath(); err != nil {
				return err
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

func (r CalculationRelation) ValidatePath() error {
	if r.Path != nil && (len(r.Path) < 2 || len(r.Path) > MaxCalculationRelationHops || r.LinkID != "" || r.Direction != "" || r.NeighborSchemaID != "" || r.Where != nil) {
		return fmt.Errorf("多跳汇总需要2至4步完整路径，不能同时声明单跳关系或顶层条件")
	}
	for _, step := range r.Steps() {
		if !definitionUUID.MatchString(step.LinkID) || !definitionUUID.MatchString(step.NeighborSchemaID) || (step.Direction != "out" && step.Direction != "in") {
			return fmt.Errorf("汇总路径的每一步需要有效关系、方向和对端模型")
		}
		if _, err := CalculationConditionFields(nil, step.Where, false); err != nil {
			return fmt.Errorf("关联汇总每步条件须使用有界的固定值标量表达式")
		}
	}
	return nil
}

func numericAggregate(op string) bool {
	return op == "sum" || op == "avg" || op == "min" || op == "max"
}

// CalculationConditionFields validates a relation step's optional
// predicate. A nil schema validates its shape before Metadata resolves the
// neighbor; a non-nil schema additionally checks stored fields and scalar types.
func CalculationConditionFields(schema *Schema, where *Expression, checkEnums bool) ([]string, error) {
	if where == nil {
		return nil, nil
	}
	return scalarConditionFields(schema, []*Expression{where}, checkEnums, true)
}
