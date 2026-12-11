package contracts

import (
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Keys are the stable property IDs emitted by source code. Values are the
// current Schema field IDs. A missing declaration preserves older callables.
func (d DataWriteCapability) ValidFieldBindings() bool {
	if d.FieldBindings == nil {
		return true
	}
	if d.LinkID != "" || len(d.FieldBindings) == 0 || len(d.FieldBindings) > 64 {
		return false
	}
	valid := func(id string) bool {
		return id != "" && len(id) <= 128 && utf8.ValidString(id) && strings.TrimSpace(id) == id && strings.IndexFunc(id, unicode.IsControl) < 0
	}
	seen := map[string]bool{}
	for key, target := range d.FieldBindings {
		if !valid(key) || !valid(target) || seen[target] {
			return false
		}
		seen[target] = true
	}
	return true
}

func (c *Callable) objectWriteGrant(op TransactionOperation) *DataWriteCapability {
	if c == nil || c.SideEffects != "dataWrite" || op.SchemaID == "" {
		return nil
	}
	for i := range c.DataWrite {
		grant := &c.DataWrite[i]
		if grant.SchemaID == op.SchemaID && grant.LinkID == "" && grant.Allows(op.Operation) && slices.Contains(grant.Operations, op.Operation) && grant.ValidFieldBindings() {
			return grant
		}
	}
	return nil
}

func remapFields[T any](values map[string]T, bindings map[string]string) (map[string]T, bool) {
	if len(values) == 0 {
		return values, true
	}
	out := make(map[string]T, len(values))
	for key, value := range values {
		target, ok := bindings[key]
		if !ok {
			return nil, false
		}
		out[target] = value
	}
	return out, true
}

// BindWriteOperation prepares the durable plan once. The runner's raw maps are
// left intact; retries use the prepared physical field IDs.
func BindWriteOperation(root, implementation *Callable, op TransactionOperation) (TransactionOperation, bool) {
	a, b := root.objectWriteGrant(op), implementation.objectWriteGrant(op)
	if a == nil || b == nil || !maps.Equal(a.FieldBindings, b.FieldBindings) {
		return op, false
	}
	if a.FieldBindings == nil {
		return op, true
	}
	var ok bool
	if op.Values, ok = remapFields(op.Values, a.FieldBindings); !ok {
		return op, false
	}
	if op.ValueRefs, ok = remapFields(op.ValueRefs, a.FieldBindings); !ok {
		return op, false
	}
	if op.Match != nil {
		match := *op.Match
		if match.Values, ok = remapFields(match.Values, a.FieldBindings); !ok {
			return op, false
		}
		op.Match = &match
	}
	return op, true
}

// Data independently checks a prepared plan against the current destinations.
func (c *Callable) AllowsPreparedWrite(op TransactionOperation) bool {
	grant := c.objectWriteGrant(op)
	if grant == nil {
		return false
	}
	if grant.FieldBindings == nil {
		return true
	}
	allowed := map[string]bool{}
	for _, id := range grant.FieldBindings {
		allowed[id] = true
	}
	for id := range op.Values {
		if !allowed[id] {
			return false
		}
	}
	for id := range op.ValueRefs {
		if !allowed[id] {
			return false
		}
	}
	if op.Match != nil {
		for id := range op.Match.Values {
			if !allowed[id] {
				return false
			}
		}
	}
	return true
}
