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
	roots := make([]*Expression, len(routing.Branches))
	for i := range routing.Branches {
		roots[i] = &routing.Branches[i].When
	}
	ids, err := scalarConditionFields(schema, roots, checkEnums, false)
	if err != nil {
		return nil, bad
	}
	return ids, nil
}
