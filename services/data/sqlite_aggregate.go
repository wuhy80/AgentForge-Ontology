package data

import (
	"database/sql/driver"
	"errors"
	"math/big"
	"strings"

	"modernc.org/sqlite"
)

// SQLite SUM can overflow before the final addition and AVG uses float64.
// Inputs are STRICT integer columns. Keep the entire sum until final rounding.
type sqliteIntegerAggregate struct {
	total, input big.Int
	count        int64
	average      bool
}

func init() {
	for name, average := range map[string]bool{"af_int_sum": false, "af_int_avg": true} {
		sqlite.MustRegisterFunction(name, &sqlite.FunctionImpl{NArgs: 1, MakeAggregate: func(sqlite.FunctionContext) (sqlite.AggregateFunction, error) {
			return &sqliteIntegerAggregate{average: average}, nil
		}})
	}
	// Only used for ordering exact aggregates. Limit parsing to bounded
	// decimal literals, even if the collation is referenced by an external file.
	sqlite.MustRegisterCollationUtf8("af_decimal", compareSQLiteDecimals)
}

func compareSQLiteDecimals(a, b string) int {
	parse := func(s string) *big.Rat {
		if len(s) > 68 || strings.Trim(s, "0123456789.-") != "" {
			return nil
		}
		r, _ := new(big.Rat).SetString(s)
		return r
	}
	x, y := parse(a), parse(b)
	if x == nil && y == nil {
		return strings.Compare(a, b)
	}
	if x == nil {
		return -1
	}
	if y == nil {
		return 1
	}
	return x.Cmp(y)
}

func (a *sqliteIntegerAggregate) Step(_ *sqlite.FunctionContext, args []driver.Value) error {
	if args[0] == nil {
		return nil
	}
	v, ok := args[0].(int64)
	if !ok {
		return errors.New("SQLite aggregate requires integers")
	}
	a.total.Add(&a.total, a.input.SetInt64(v))
	a.count++
	return nil
}
func (a *sqliteIntegerAggregate) WindowInverse(*sqlite.FunctionContext, []driver.Value) error {
	return errors.New("window aggregates unsupported")
}
func (a *sqliteIntegerAggregate) Final(*sqlite.FunctionContext) {}
func (a *sqliteIntegerAggregate) WindowValue(*sqlite.FunctionContext) (driver.Value, error) {
	if a.count == 0 {
		return nil, nil
	}
	if !a.average {
		return a.total.String(), nil
	}
	value := new(big.Rat).SetFrac(&a.total, big.NewInt(a.count)).FloatString(4)
	if value == "-0.0000" {
		value = "0.0000"
	}
	return value, nil
}

func sqliteNumericExpression(op, column string) string {
	if op == "sum" || op == "avg" {
		return "af_int_" + op + "(" + column + ")"
	}
	return strings.ToUpper(op) + "(" + column + ")"
}
