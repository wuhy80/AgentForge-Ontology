package contracts

import (
	"bytes"
	"encoding/json"
	"errors"
)

// Shared by frozen lifecycle routes and relation calculations. Budgets apply
// across all roots, so multiple branches cannot multiply the allowed work.
func scalarConditionFields(schema *Schema, roots []*Expression, checkEnums, rejectDeprecated bool) ([]string, error) {
	bad := errors.New("invalid scalar condition")
	fields := map[string]Property{}
	if schema != nil {
		for _, p := range schema.Properties {
			fields[p.ID] = p
		}
	}
	seen := map[string]bool{}
	var ids []string
	nodes := 0
	var walk func(*Expression, int) error
	walk = func(e *Expression, depth int) error {
		nodes++
		if e == nil || nodes > 64 || depth > 4 || e.Parameter != "" || e.ValueRef != nil {
			return bad
		}
		if e.Op == "and" || e.Op == "or" || e.Op == "not" {
			if e.Field != "" || len(e.Value) > 0 || len(e.Args) == 0 || (e.Op == "not" && len(e.Args) != 1) {
				return bad
			}
			for i := range e.Args {
				if err := walk(&e.Args[i], depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		if e.Field == "" || len(e.Field) > 128 || len(e.Args) > 0 {
			return bad
		}
		p, ok := fields[e.Field]
		if schema != nil && (!ok || p.Calculation != nil || p.FileKind != "" || p.DataType == "longtext" || rejectDeprecated && p.Deprecated) {
			return bad
		}
		if !seen[e.Field] {
			seen[e.Field] = true
			ids = append(ids, e.Field)
		}
		if e.Op == "isNull" || e.Op == "isNotNull" {
			if len(e.Value) != 0 {
				return bad
			}
			return nil
		}
		if e.Op != "eq" && e.Op != "ne" && e.Op != "lt" && e.Op != "lte" && e.Op != "gt" && e.Op != "gte" && e.Op != "in" && e.Op != "notIn" {
			return bad
		}
		if schema != nil && (p.DataType == "boolean" || p.EnumID != "") && e.Op != "eq" && e.Op != "ne" && e.Op != "in" && e.Op != "notIn" {
			return bad
		}
		values := []json.RawMessage{e.Value}
		if e.Op == "in" || e.Op == "notIn" {
			values = nil
			if json.Unmarshal(e.Value, &values) != nil || len(values) < 1 || len(values) > 20 {
				return bad
			}
		}
		for _, v := range values {
			v = bytes.TrimSpace(v)
			if len(v) == 0 || bytes.Equal(v, []byte("null")) {
				return bad
			}
			if schema != nil {
				if !validCallableSampleValue(p, v) || checkEnums && ValidateEnumValue(p, v, true) != nil {
					return bad
				}
			} else {
				// All supported scalar values are JSON strings or booleans;
				// exact numbers deliberately never accept JSON numbers.
				var value string
				if !bytes.Equal(v, []byte("true")) && !bytes.Equal(v, []byte("false")) && json.Unmarshal(v, &value) != nil {
					return bad
				}
			}
		}
		return nil
	}
	for _, root := range roots {
		if err := walk(root, 0); err != nil {
			return nil, err
		}
	}
	return ids, nil
}
