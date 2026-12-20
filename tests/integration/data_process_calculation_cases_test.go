package integration_test

import (
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func calculationProcessCases(t *testing.T, admin *publicSecurityHTTP, baseURL string, publish func(c.Definition) c.CurrentDefinition) []processQueryCase {
	t.Helper()
	const roots = 16
	price, quantity, amount := c.NewID(), c.NewID(), c.NewID()
	virtualProduct, virtualSum := c.NewID(), c.NewID()
	storedProduct, storedSum := c.NewID(), c.NewID()
	count, total := c.NewID(), c.NewID()

	arithmetic := func(id, name, strategy, op string) c.Property {
		return c.Property{ID: id, Name: name, DataType: "decimal", Precision: 38, Scale: 2, Nullable: true, ReadOnly: true,
			Calculation: &c.Calculation{Strategy: strategy, Expression: c.CalculationExpression{
				Op: op, Args: []c.CalculationField{{FieldID: price}, {FieldID: quantity}},
			}}}
	}
	root := publish(c.Definition{Kind: c.KindSchema, Name: "进程计算对象", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: price, Name: "单价", DataType: "decimal", Precision: 18, Scale: 3, Required: true},
			{ID: quantity, Name: "数量", DataType: "int64", Required: true},
			arithmetic(virtualProduct, "虚拟乘积", "virtual", "multiply"),
			arithmetic(virtualSum, "虚拟加和", "virtual", "add"),
			arithmetic(storedProduct, "存储乘积", "stored_sync", "multiply"),
			arithmetic(storedSum, "存储加和", "stored_sync", "add"),
		},
	}})
	item := publish(c.Definition{Kind: c.KindSchema, Name: "进程计算明细", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: amount, Name: "金额", DataType: "decimal", Precision: 24, Scale: 2, Nullable: true},
		},
	}})
	rootID, itemID := root.Definition.ID, item.Definition.ID
	link := publish(c.Definition{Kind: c.KindLink, Name: "进程计算归属", Link: &c.Link{
		SourceSchemaID: itemID, TargetSchemaID: rootID, ForwardName: "所属对象", ReverseName: "关联明细",
		Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
	}})
	linkID := link.Definition.ID
	rollup := func(id, name, op, field string) c.Property {
		return c.Property{ID: id, Name: name, DataType: "decimal", Precision: 30, Scale: 2, Nullable: true, ReadOnly: true,
			Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{
				Op: op, Relation: &c.CalculationRelation{LinkID: linkID, Direction: "in", NeighborSchemaID: itemID, FieldID: field},
			}}}
	}
	root.Definition.Schema.Properties = append(root.Definition.Schema.Properties,
		rollup(count, "明细数量", "count", ""), rollup(total, "明细合计", "sum", amount))
	path := baseURL + "/metadata/definitions/" + rootID
	header := admin.request("PUT", path+"/draft", root.Definition, map[string]string{"If-Match": strconv.Quote(root.ETag)}, 200, nil)
	admin.request("POST", path+"/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)

	insert := func(schema string, values map[string]json.RawMessage) string {
		t.Helper()
		var row c.Instance
		admin.request("POST", baseURL+"/data/schemas/"+schema+"/instances",
			c.WriteRequest{IdempotencyKey: c.NewID(), Values: values}, nil, 201, &row)
		if row.ID == "" || row.SchemaID != schema {
			t.Fatal("calculation fixture insert identity mismatch")
		}
		return row.ID
	}
	attach := func(child, parent string) {
		t.Helper()
		admin.request("POST", baseURL+"/data/links/"+linkID+"/instances",
			c.LinkWriteRequest{SourceID: child, TargetID: parent}, nil, 201, nil)
	}
	large := insert(itemID, map[string]json.RawMessage{amount: raw("9007199254740993.01")})
	empty := insert(itemID, map[string]json.RawMessage{amount: raw(nil)})
	want := make(map[string]map[string]string, roots)
	for n := 1; n <= roots; n++ {
		unit, qty := fmt.Sprintf("%d.335", n), strconv.Itoa(n)
		id := insert(rootID, map[string]json.RawMessage{price: raw(unit), quantity: raw(qty)})
		if want[id] != nil {
			t.Fatal("duplicate calculation fixture root")
		}
		// Round positive thousandths to cents independently of the calculation engine.
		cents := ((1000*n+335)*n + 5) / 10
		product := fmt.Sprintf(`"%d.%02d"`, cents/100, cents%100)
		sum := fmt.Sprintf(`"%d.34"`, 2*n)
		values := map[string]string{
			price: strconv.Quote(unit), quantity: strconv.Quote(qty),
			virtualProduct: product, storedProduct: product, virtualSum: sum, storedSum: sum,
			count: `"0.00"`, total: "null",
		}
		// Keep one root without edges and one with only a null amount.
		if n == 2 {
			attach(empty, id)
			values[count] = `"1.00"`
		} else if n > 2 {
			attach(large, id)
			attach(insert(itemID, map[string]json.RawMessage{amount: raw(fmt.Sprintf("0.%02d", n))}), id)
			values[count] = `"2.00"`
			values[total] = fmt.Sprintf(`"9007199254740993.%02d"`, n+1)
			if n%2 == 0 {
				attach(empty, id)
				values[count] = `"3.00"`
			}
		}
		want[id] = values
	}

	projection := func(name string, fields ...string) processQueryCase {
		return processQueryCase{
			name: name,
			spec: c.QuerySpec{From: c.Source{SchemaID: rootID}, Select: fields, Page: c.Page{Limit: roots}},
			check: func(result c.QueryResult) error {
				if result.RowMode || result.AggregateMode || result.HasMore || result.NextCursor != "" || len(result.Data) != roots {
					return fmt.Errorf("%s: unexpected calculation page", name)
				}
				if len(result.Fields) != len(fields) {
					return fmt.Errorf("%s: unexpected field count", name)
				}
				for i, field := range fields {
					if result.Fields[i].ID != field {
						return fmt.Errorf("%s: unexpected field at column %d", name, i)
					}
				}
				seen := make(map[string]bool, roots)
				for i, row := range result.Data {
					expected := want[row.ID]
					if row.SchemaID != rootID || expected == nil || seen[row.ID] || len(row.Values) != len(fields) {
						return fmt.Errorf("%s: invalid root or projection at row %d", name, i)
					}
					seen[row.ID] = true
					for j, field := range fields {
						if string(row.Values[field]) != expected[field] {
							return fmt.Errorf("%s: value mismatch at row %d column %d", name, i, j)
						}
					}
				}
				return nil
			},
		}
	}
	return []processQueryCase{
		projection("direct", price, quantity),
		projection("virtual", virtualProduct, virtualSum),
		projection("stored_sync", storedProduct, storedSum),
		projection("relation", count, total),
	}
}
