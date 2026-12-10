package contracts

import "fmt"

type Calculation struct {
	Strategy   string                `json:"strategy"`
	Expression CalculationExpression `json:"expression"`
}

type CalculationExpression struct {
	Op   string             `json:"op"`
	Args []CalculationField `json:"args"`
}

type CalculationField struct {
	FieldID string `json:"fieldId"`
}

// ValidateCalculations admits bounded arithmetic over two stored numeric fields.
func ValidateCalculations(s *Schema) error {
	var fields map[string]Property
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
