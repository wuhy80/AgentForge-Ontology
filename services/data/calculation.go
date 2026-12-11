package data

import (
	"encoding/json"
	"fmt"
	"math/big"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func storedCalculation(field c.Property) bool {
	return field.Calculation != nil && field.Calculation.Strategy == "stored_sync"
}

func calculationQueryColumn(schema *c.Schema, field c.Property) (string, error) {
	if storedCalculation(field) {
		return quote(columnName(field.ID)), nil
	}
	return calculationExpression(schema, field)
}

// calculationExpression only admits expressions whose entire declared
// operand domains fit in exact MySQL decimal arithmetic and the output type.
func calculationExpression(schema *c.Schema, field c.Property) (string, error) {
	unsupported := problem(422, "unsupported_calculation", "计算属性的数值范围无法保证精确筛选和排序")
	if schema.StorageBinding != nil || field.Calculation == nil || len(field.Calculation.Expression.Args) != 2 {
		return "", unsupported
	}
	var columns [2]string
	var digits, scales [2]int
	for i, arg := range field.Calculation.Expression.Args {
		input, ok := findProperty(schema, arg.FieldID)
		if !ok || input.ID != arg.FieldID || input.Calculation != nil {
			return "", unsupported
		}
		columns[i] = quote(columnName(input.ID))
		switch input.DataType {
		case "int64":
			digits[i] = 19
			columns[i] = "CAST(" + columns[i] + " AS DECIMAL(19,0))"
		case "decimal":
			digits[i], scales[i] = input.Precision-input.Scale, input.Scale
		default:
			return "", unsupported
		}
	}
	integer, scale := max(digits[0], digits[1])+1, max(scales[0], scales[1])
	var op string
	switch field.Calculation.Expression.Op {
	case "add":
		op = "+"
	case "subtract":
		op = "-"
	case "multiply":
		op = "*"
		integer, scale = digits[0]+digits[1], scales[0]+scales[1]
		if field.Scale < scale {
			integer++
		}
	default:
		return "", unsupported
	}
	if scale > 30 || integer+scale > 65 || integer > field.Precision-field.Scale {
		return "", unsupported
	}
	return fmt.Sprintf("CAST(ROUND((%s %s %s), %d) AS DECIMAL(%d,%d))",
		columns[0], op, columns[1], field.Scale, field.Precision, field.Scale), nil
}

// Generated columns follow their inputs, even if the logical definition lists
// a calculated property first. Mutation planners still bind only base fields.
func physicalProperties(fields []c.Property) []c.Property {
	out := storedProperties(fields)
	for _, field := range fields {
		if storedCalculation(field) {
			out = append(out, field)
		}
	}
	return out
}

func storedProperties(fields []c.Property) []c.Property {
	out := make([]c.Property, 0, len(fields))
	for _, field := range fields {
		if field.Calculation == nil {
			out = append(out, field)
		}
	}
	return out
}

func readableCalculation(field c.Property, allowed []string) bool {
	if !fieldAllowed(allowed, field.ID) {
		return false
	}
	for _, arg := range field.Calculation.Expression.Args {
		if !fieldAllowed(allowed, arg.FieldID) {
			return false
		}
	}
	return true
}

func calculateProperty(field c.Property, values map[string]json.RawMessage) (json.RawMessage, error) {
	f := field.Calculation.Expression
	if f.Relation != nil || len(f.Args) != 2 {
		return nil, problem(422, "unsupported_calculation", "关联计算需要经过授权的汇总计划")
	}
	var args [2]big.Rat
	for i, input := range f.Args {
		raw := values[input.FieldID]
		if string(raw) == "null" {
			return json.RawMessage("null"), nil
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return nil, problem(500, "calculation_input_invalid", "计算属性的存储值不可用")
		}
		if _, ok := args[i].SetString(value); !ok {
			return nil, problem(500, "calculation_input_invalid", "计算属性的存储值不可用")
		}
	}
	var result big.Rat
	switch f.Op {
	case "add":
		result.Add(&args[0], &args[1])
	case "subtract":
		result.Sub(&args[0], &args[1])
	case "multiply":
		result.Mul(&args[0], &args[1])
	}
	raw, err := json.Marshal(result.FloatString(field.Scale))
	if err != nil {
		return nil, err
	}
	if _, err := typedValue(field, raw); err != nil {
		return nil, fieldProblem(field.ID, problem(422, "calculation_overflow", "计算结果超出属性声明精度"))
	}
	return raw, nil
}
