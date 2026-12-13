package contracts

import (
	"bytes"
	"encoding/json"
	"errors"
)

const MaxLifecycleRouteHops = 8

type LifecycleRouting struct {
	Branches            []LifecycleBranch `json:"branches"`
	DefaultTransitionID string            `json:"defaultTransitionId"`
}

type LifecycleBranch struct {
	When         Expression `json:"when"`
	TransitionID string     `json:"transitionId"`
}

func EqualLifecycleRouting(a, b *LifecycleRouting) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// LifecycleRoutingFields validates a bounded scalar predicate tree and returns
// its stable field IDs. Metadata checks enum membership after resolving enums.
func LifecycleRoutingFields(schema *Schema, routing *LifecycleRouting, checkEnums bool) ([]string, error) {
	bad := errors.New("invalid lifecycle routing predicate")
	if routing == nil {
		return nil, nil
	}
	if len(routing.Branches) < 1 || len(routing.Branches) > 8 {
		return nil, bad
	}
	fields := map[string]Property{}
	for _, p := range schema.Properties {
		fields[p.ID] = p
	}
	seen := map[string]bool{}
	var ids []string
	nodes := 0
	var walk func(*Expression, int) error
	walk = func(e *Expression, depth int) error {
		nodes++
		if nodes > 64 || depth > 4 || e.Parameter != "" || e.ValueRef != nil {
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
		p, ok := fields[e.Field]
		if !ok || p.Calculation != nil || p.FileKind != "" || p.DataType == "longtext" || len(e.Args) > 0 {
			return bad
		}
		if !seen[p.ID] {
			seen[p.ID] = true
			ids = append(ids, p.ID)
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
		if (p.DataType == "boolean" || p.EnumID != "") && e.Op != "eq" && e.Op != "ne" && e.Op != "in" && e.Op != "notIn" {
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
			if len(v) == 0 || bytes.Equal(bytes.TrimSpace(v), []byte("null")) || !validCallableSampleValue(p, v) {
				return bad
			}
			if checkEnums && ValidateEnumValue(p, v, true) != nil {
				return bad
			}
		}
		return nil
	}
	for i := range routing.Branches {
		if err := walk(&routing.Branches[i].When, 0); err != nil {
			return nil, err
		}
	}
	return ids, nil
}
