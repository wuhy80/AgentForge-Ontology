package data

import (
	"database/sql/driver"
	"errors"
	"math/big"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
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
	sqlite.MustRegisterDeterministicScalarFunction("af_int_avg_from_sum", 2, sqliteAverageFromSum)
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
	return sqliteIntegerAverage(&a.total, a.count), nil
}

func sqliteIntegerAverage(total *big.Int, count int64) string {
	value := new(big.Rat).SetFrac(total, big.NewInt(count)).FloatString(4)
	if value == "-0.0000" {
		value = "0.0000"
	}
	return value
}

func sqliteAverageFromSum(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	if args[0] == nil || args[1] == nil {
		return nil, nil
	}
	count, ok := args[1].(int64)
	if !ok || count < 0 {
		return nil, errors.New("invalid SQLite aggregate count")
	}
	if count == 0 {
		return nil, nil
	}
	// An int64 value times an int64 count needs at most 38 digits and a sign.
	s, ok := args[0].(string)
	if !ok || len(s) > 39 {
		return nil, errors.New("invalid SQLite integer sum")
	}
	total, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return nil, errors.New("invalid SQLite integer sum")
	}
	return sqliteIntegerAverage(total, count), nil
}

// SUM and AVG projections still hold their resolved, quoted input columns.
// Match these after binding so names and IDs agree, but join roles stay distinct.
func compileSQLiteSumAvg(agg *c.AggregateQuery, projections []string) {
	expressions := projections[len(agg.GroupBy):]
	sums := make(map[string]string)
	for i, m := range agg.Measures {
		if m.Op == "sum" {
			column := expressions[i]
			expressions[i] = "af_int_sum(" + column + ")"
			sums[column] = expressions[i]
		}
	}
	for i, m := range agg.Measures {
		if m.Op != "avg" {
			continue
		}
		column := expressions[i]
		if sum, ok := sums[column]; ok {
			// SQLite shares identical aggregate calls. COUNT(column) skips NULLs.
			expressions[i] = "af_int_avg_from_sum(" + sum + ",COUNT(" + column + "))"
		} else {
			expressions[i] = "af_int_avg(" + column + ")"
		}
	}
}
