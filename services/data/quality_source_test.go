package data

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMappedDataQualityExactDuplicatesAndPages(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		dsn := os.Getenv("MYSQL_SOURCE_TEST_DSN")
		if driver == "postgresql" {
			dsn = os.Getenv("POSTGRES_SOURCE_TEST_DSN")
		}
		for _, keyType := range []string{"int64", "uuid"} {
			t.Run(driver+"/"+keyType, func(t *testing.T) {
				f := newMappedSourcePair(t, driver, dsn, driver, dsn)
				table := "quality_" + strings.ReplaceAll(c.NewID(), "-", "")
				idSQL := "BIGINT"
				ids := []string{"1", "2", "3", "4", "5"}
				if keyType == "uuid" {
					idSQL = "CHAR(36)"
					if driver == "postgresql" {
						idSQL = "UUID"
					}
					for i := range ids {
						ids[i] = c.NewID()
					}
				}
				f.createTable(0, table, "tenant VARCHAR(128) NOT NULL,id "+idSQL+" NOT NULL,code VARCHAR(255) NOT NULL,department VARCHAR(255),amount DECIMAL(24,3),PRIMARY KEY(tenant,id)")
				source := f.sources[0]
				namespace, _ := sourceNamespace(source, "")
				d := c.Definition{ID: c.NewID(), TenantID: f.tenant, Kind: c.KindSchema, Name: "质量检查来源", Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{DataSourceID: source.ID, Namespace: namespace, Table: table, IDColumn: "id", TenantColumn: "tenant"}}}
				code, department, amount := c.NewID(), c.NewID(), c.NewID()
				d.Schema.Properties = []c.Property{
					{ID: code, Name: "编码", DataType: "string", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "code"}},
					{ID: department, Name: "部门", DataType: "string", Nullable: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "department"}},
					{ID: amount, Name: "金额", DataType: "decimal", Precision: 24, Scale: 3, Nullable: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "amount"}},
				}
				duplicate := qualityDuplicate("部门金额重复", department, amount)
				assertion := qualityAssertion("金额上限", amount, "lte", "9007199254740993.001", false)
				d.Schema.QualityRules = []c.DataQualityRule{duplicate, assertion}
				for i, row := range []struct{ tenant, department, amount string }{
					{f.tenant, "D", "9007199254740993.001"}, {f.tenant, "D", "9007199254740993.001"},
					{f.tenant, "D", "9007199254740993.002"}, {f.tenant, "d", "9007199254740993.001"},
					{f.tenant, "d ", "9007199254740993.001"},
				} {
					f.exec(0, "INSERT INTO "+f.qualified(0, table)+" (tenant,id,code,department,amount) VALUES (?,?,?,?,?)", row.tenant, ids[i], "C"+strconv.Itoa(i), row.department, row.amount)
				}
				foreignID := "99"
				if keyType == "uuid" {
					foreignID = c.NewID()
				}
				f.exec(0, "INSERT INTO "+f.qualified(0, table)+" (tenant,id,code,department,amount) VALUES (?,?,?,?,?)", strings.ToUpper(f.tenant), foreignID, "FOREIGN", "d", "9007199254740993.001")
				publishRowDefinition(t, f, d)
				path := "/data/schemas/" + d.ID + "/quality/check"
				cursor, count := "", 0
				issues := map[string][]string{}
				for page := 0; page < 5; page++ {
					response := f.request("POST", path, c.DataQualityCheckRequest{Limit: 1, Cursor: cursor}, false)
					if response.Code != 200 {
						t.Fatalf("quality page: %d %s", response.Code, response.Body)
					}
					result := mutationDecode[c.DataQualityCheckResult](t, response)
					count += result.Checked
					for _, issue := range result.Data {
						issues[issue.Instance.ID] = issue.RuleIDs
						if string(issue.Instance.Values[amount]) != `"9007199254740993.001"` && string(issue.Instance.Values[amount]) != `"9007199254740993.002"` {
							t.Fatal("decimal precision changed in quality response")
						}
					}
					if result.HasMore != (page < 4) {
						t.Fatalf("wrong scan continuation: %+v", result)
					}
					cursor = result.NextCursor
				}
				if count != 5 || len(issues) != 3 || len(issues[ids[0]]) != 1 || issues[ids[0]][0] != duplicate.ID || issues[ids[1]][0] != duplicate.ID || issues[ids[2]][0] != assertion.ID {
					t.Fatalf("source quality, tenant scope, exact keys or comparison wrong: %+v", issues)
				}
				for i, department := range []any{nil, nil, "", ""} {
					id := strconv.Itoa(10 + i)
					if keyType == "uuid" {
						id = c.NewID()
					}
					f.exec(0, "INSERT INTO "+f.qualified(0, table)+" (tenant,id,code,department,amount) VALUES (?,?,?,?,?)", f.tenant, id, "C"+strconv.Itoa(10+i), department, "9007199254740993.001")
				}
				nulls := f.request("POST", path, c.DataQualityCheckRequest{RuleIDs: []string{duplicate.ID}}, false)
				if nulls.Code != 200 || len(mutationDecode[c.DataQualityCheckResult](t, nulls).Data) != 4 {
					t.Fatalf("NULL must be excluded and empty strings included in duplicate detection: %d %s", nulls.Code, nulls.Body)
				}
				f.decision.RowFilter = &c.Expression{Op: "ne", Field: code, Value: raw("C1")}
				response := f.request("POST", path, c.DataQualityCheckRequest{RuleIDs: []string{duplicate.ID}}, false)
				if response.Code != 200 || len(mutationDecode[c.DataQualityCheckResult](t, response).Data) != 2 {
					t.Fatalf("hidden source row inferred through duplicate check: %d %s", response.Code, response.Body)
				}
			})
		}
	}
}

func TestMappedDataQualityEnforcesWrites(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			f := mappedWriteSourceFixture(t, driver, "column", "")
			if err := InitializeMappedWrites(f.ctx, f.cfg, f.source.TenantID, f.current.Definition.ID); err != nil {
				t.Fatal(err)
			}
			request := c.WriteRequest{IdempotencyKey: c.NewID(), Values: f.values("old", "-1.0000")}
			created := f.request("POST", f.base(), request, "")
			f.requireStatus(created, 201)
			row := mutationDecode[c.Instance](t, created)
			previous := f.current
			f.current.Definition.Schema.QualityRules = []c.DataQualityRule{qualityAssertion("金额非负", f.amount, "gte", "0.0000", true)}
			f.current.ETag = digest(f.current.Definition)
			operation := c.NewID()
			if _, err := f.h.prepareMapped(f.ctx, c.PrepareRequest{Definition: f.current.Definition, PreviousDigest: previous.ETag, Digest: f.current.ETag, OperationID: operation}); err != nil {
				t.Fatal(err)
			}
			f.requireStatus(f.request("POST", "/internal/publications/activate", c.ActivateRequest{DefinitionID: f.current.Definition.ID, Digest: f.current.ETag, OperationID: operation}, ""), 200)
			bad := f.request("POST", f.base(), c.WriteRequest{IdempotencyKey: c.NewID(), Values: f.values("bad", "-0.0001")}, "")
			f.requireStatus(bad, 422)
			if !strings.Contains(bad.Body.String(), "quality_violation") {
				t.Fatalf("wrong source validation error: %s", bad.Body)
			}
			replay := f.request("POST", f.base(), request, "")
			f.requireStatus(replay, 200)
			if mutationDecode[c.Instance](t, replay).ID != row.ID {
				t.Fatal("source quality change retried committed create")
			}
			refreshed := f.request("GET", f.base()+"/"+row.ID, nil, "")
			f.requireStatus(refreshed, 200)
			current := mutationDecode[c.Instance](t, refreshed)
			response := f.request("PATCH", f.base()+"/"+row.ID, c.WriteRequest{Values: map[string]json.RawMessage{f.amount: raw("0.0000")}}, current.ETag)
			f.requireStatus(response, 200)
			result := f.request("POST", "/data/schemas/"+f.current.Definition.ID+"/quality/check", c.DataQualityCheckRequest{}, "")
			f.requireStatus(result, 200)
			if checked := mutationDecode[c.DataQualityCheckResult](t, result); checked.Checked != 1 || len(checked.Data) != 0 {
				t.Fatal("corrected source record still fails quality check")
			}
		})
	}
}
