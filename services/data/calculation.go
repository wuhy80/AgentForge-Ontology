package data

import (
	"encoding/json"
	"math/big"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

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
