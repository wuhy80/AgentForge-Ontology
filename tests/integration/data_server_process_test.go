package integration_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// The launcher owns all four disposable databases and migrates them explicitly.
// Check every target before allowing bootstrap to write to the first one.
func TestDataServerProcess(t *testing.T) {
	metadataBinary, dataBinary := os.Getenv("ONTOLOGY_TEST_METADATA_BINARY"), os.Getenv("ONTOLOGY_TEST_DATA_BINARY")
	if metadataBinary == "" || dataBinary == "" {
		t.Skip("set ONTOLOGY_TEST_METADATA_BINARY and ONTOLOGY_TEST_DATA_BINARY for the paired server tests")
	}
	binaryPath := func(value string) string {
		t.Helper()
		path, err := filepath.Abs(value)
		if err != nil {
			t.Fatal("invalid server binary path")
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			t.Fatal("expected a local server executable")
		}
		return path
	}
	metadataBinary, dataBinary = binaryPath(metadataBinary), binaryPath(dataBinary)
	opa, err := url.Parse(os.Getenv("ONTOLOGY_TEST_OPA_URL"))
	if err != nil || opa.Scheme != "http" || !metadataProcessAddress(opa.Host) || opa.User != nil ||
		(opa.Path != "" && opa.Path != "/") || opa.RawQuery != "" || opa.Fragment != "" {
		t.Fatal("expected a local OPA test endpoint")
	}
	targets := []struct {
		name, driver, metadataKey, dataKey, metadataDSN, dataDSN string
	}{
		{"MySQL", "mysql", "ONTOLOGY_MYSQL_DSN", "ONTOLOGY_MYSQL_DSN",
			os.Getenv("ONTOLOGY_TEST_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_DSN")},
		{"PostgreSQL", "postgresql", "ONTOLOGY_METADATA_POSTGRES_DSN", "ONTOLOGY_DATA_POSTGRES_DSN",
			os.Getenv("ONTOLOGY_TEST_METADATA_POSTGRES_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_POSTGRES_DSN")},
	}
	for _, target := range targets {
		if !metadataProcessDatabase(target.driver, target.metadataDSN) || !dataServerProcessDatabase(target.driver, target.dataDSN) {
			t.Fatalf("refusing unverified %s process databases", target.name)
		}
	}
	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			// Reserve Data's port while Metadata bootstraps and binds its own.
			reserved, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal("allocate Data loopback port")
			}
			defer reserved.Close()
			metadataAddr, dataAddr := metadataProcessPort(t), reserved.Addr().String()
			client := &http.Client{
				Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
				Timeout:       20 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			admin := metadataProcessBrowser{t: t, client: client, origin: "http://" + metadataAddr}
			data := metadataProcessBrowser{t: t, client: client, origin: "http://" + dataAddr}

			// Each binary sees only its own store. Both public HTTP origins
			// match the actual listeners, including their different ports.
			service := rand.Text() + rand.Text()
			metadataEnv := []string{
				"ONTOLOGY_METADATA_DB_DRIVER=" + target.driver,
				target.metadataKey + "=" + target.metadataDSN,
				"ONTOLOGY_LISTEN=" + metadataAddr,
				"ONTOLOGY_PUBLIC_ORIGIN=" + admin.origin,
				"ONTOLOGY_ADDITIONAL_PUBLIC_ORIGINS=" + data.origin,
				"ONTOLOGY_DATA_URL=" + data.origin,
				"ONTOLOGY_OPA_URL=http://" + opa.Host,
				"ONTOLOGY_SERVICE_TOKEN=" + service,
			}
			dataEnv := []string{
				"ONTOLOGY_DATA_DB_DRIVER=" + target.driver,
				target.dataKey + "=" + target.dataDSN,
				"ONTOLOGY_LISTEN=" + dataAddr,
				"ONTOLOGY_METADATA_URL=" + admin.origin,
				"ONTOLOGY_SERVICE_TOKEN=" + service,
				"ONTOLOGY_CURSOR_SECRET=" + rand.Text() + rand.Text(),
			}
			login := c.LoginRequest{Tenant: "process-" + c.NewID(), Username: "admin-" + c.NewID(), Password: rand.Text()}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			bootstrap := exec.CommandContext(ctx, metadataBinary, "-bootstrap-admin")
			bootstrap.Env = append(metadataEnv, "ONTOLOGY_BOOTSTRAP_TENANT="+login.Tenant,
				"ONTOLOGY_BOOTSTRAP_USERNAME="+login.Username, "ONTOLOGY_BOOTSTRAP_PASSWORD="+login.Password)
			if bootstrap.Run() != nil {
				t.Fatal("Metadata administrator bootstrap failed")
			}

			// start waits for /readyz, reaps the specific process on stop
			// and also registers cleanup for failed assertions.
			admin.start(metadataBinary, metadataEnv)
			admin.login(login)
			if reserved.Close() != nil {
				t.Fatal("release Data loopback port")
			}
			data.cookie, data.csrf = admin.cookie, admin.csrf
			startData := func(modelEnv ...string) func() {
				t.Helper()
				t.Log("starting Data server")
				stop := data.start(dataBinary, append(dataEnv, modelEnv...))
				var caps struct {
					Backend                string `json:"backend"`
					SchemaInheritance      bool   `json:"schemaInheritance"`
					SubtypeQueries         bool   `json:"subtypeQueries"`
					SchemaFamilyMigrations bool   `json:"schemaFamilyMigrations"`
					SemanticSearch         *bool  `json:"semanticSearch"`
					KnowledgeAnswers       *bool  `json:"knowledgeAnswers"`
				}
				data.call("GET", "/data/capabilities", nil, 200, &caps)
				if caps.Backend != target.driver || !caps.SchemaInheritance || !caps.SubtypeQueries || !caps.SchemaFamilyMigrations {
					t.Fatal("unexpected Data backend or inheritance capabilities")
				}
				configured := len(modelEnv) != 0
				if caps.SemanticSearch == nil || caps.KnowledgeAnswers == nil || *caps.SemanticSearch != configured || *caps.KnowledgeAnswers != configured {
					t.Fatal("Data semantic capabilities do not match the process configuration")
				}
				return stop
			}
			stopData := startData()
			verifyDataServerProcess(t, admin, data, login.Tenant, func() {
				// Allocate the fixture while both service ports are still bound.
				modelEnv := dataServerSemanticEnv(t)
				stopData()
				startData(modelEnv...)
			})
		})
	}
}

// Only normalize the exact database suffix for validation. Reuse the Metadata
// driver's loopback, syntax and option checks. Launch with the original DSN.
func dataServerProcessDatabase(driver, value string) bool {
	options := "?parseTime=true"
	if driver == "postgresql" {
		options = "?sslmode=disable"
	}
	prefix, ok := strings.CutSuffix(value, "/security_data_process"+options)
	return ok && metadataProcessDatabase(driver, prefix+"/security_process"+options)
}

// Scope If-Match to one request while retaining the process browser's
// cookie, CSRF, origin, redirect policy and redacted failure handling.
type dataServerMatchTransport struct {
	http.RoundTripper
	etag string
}

func (m dataServerMatchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("If-Match", strconv.Quote(m.etag))
	return m.RoundTripper.RoundTrip(req)
}

func (b metadataProcessBrowser) withIfMatch(etag string) *metadataProcessBrowser {
	b.t.Helper()
	if etag == "" {
		b.t.Fatal("missing request precondition")
	}
	client := *b.client
	client.Transport = dataServerMatchTransport{client.Transport, etag}
	b.client = &client
	return &b
}

func (b metadataProcessBrowser) callIfMatch(method, path, etag string, input, out any) {
	b.t.Helper()
	b.withIfMatch(etag).call(method, path, input, 200, out)
}

func verifyDataServerProcess(t *testing.T, admin, data metadataProcessBrowser, tenant string, restartData func()) {
	var category, group c.Organization
	admin.call("POST", "/metadata/categories", c.Organization{Name: "数据进程验证"}, 201, &category)
	admin.call("POST", "/metadata/groups", c.Organization{CategoryID: category.ID, Name: "资料模型"}, 201, &group)
	if category.ID == "" || group.ID == "" || category.TenantID != tenant || group.TenantID != tenant || group.CategoryID != category.ID {
		t.Fatal("invalid process model directory")
	}
	publish := func(name string, schema *c.Schema) c.CurrentDefinition {
		t.Helper()
		schema.Mode, schema.StorageLayout = "schema_2_db", "single"
		input := c.Definition{CategoryID: category.ID, GroupID: group.ID, Kind: c.KindSchema, Name: name, Schema: schema}
		var draft, current c.CurrentDefinition
		admin.call("POST", "/metadata/definitions", input, 201, &draft)
		if draft.Status != "draft" || draft.Definition.ID == "" || draft.Definition.TenantID != tenant {
			t.Fatal("invalid managed Schema draft")
		}
		path := "/metadata/definitions/" + url.PathEscape(draft.Definition.ID)
		var publication c.Publication
		admin.callIfMatch("POST", path+"/publish", draft.ETag, nil, &publication)
		if publication.Status != "succeeded" || publication.DefinitionID != draft.Definition.ID {
			t.Fatal("managed Schema publication failed")
		}
		admin.call("GET", path, nil, 200, &current)
		if current.Status != "active" || current.ETag == "" || current.Definition.ID != draft.Definition.ID ||
			current.Definition.Schema == nil || current.Definition.Schema.Abstract != schema.Abstract {
			t.Fatal("unexpected current managed Schema")
		}
		return current
	}
	code, note := c.NewID(), c.NewID()
	root := publish("资料", &c.Schema{Abstract: true, Properties: []c.Property{
		{ID: code, Name: "资料编号", DataType: "string", Required: true},
	}})
	child := publish("笔记", &c.Schema{BaseSchemaRef: &c.SchemaReference{ID: root.Definition.ID}, Properties: []c.Property{
		{ID: note, Name: "笔记内容", DataType: "string", Required: true},
	}})
	rootID, childID := root.Definition.ID, child.Definition.ID
	if !slices.ContainsFunc(child.Definition.Schema.Properties, func(field c.Property) bool {
		return field.ID == code && field.InheritedFrom == rootID
	}) {
		t.Fatal("child lost the inherited field identity")
	}

	const codeValue, noteValue = `"A-01"`, `"原始笔记"`
	var denied c.Error
	data.call("POST", "/data/schemas/"+url.PathEscape(rootID)+"/instances", c.WriteRequest{
		IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{code: json.RawMessage(codeValue)},
	}, 422, &denied)
	if denied.Code != "abstract_schema" {
		t.Fatal("unexpected abstract instance rejection")
	}
	instances := "/data/schemas/" + url.PathEscape(childID) + "/instances"
	write := c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{
		code: json.RawMessage(codeValue), note: json.RawMessage(noteValue),
	}}
	withoutCSRF := data
	withoutCSRF.csrf = ""
	withoutCSRF.call("POST", instances, write, 403, nil)
	var created c.Instance
	data.call("POST", instances, write, 201, &created)
	if created.ID == "" || created.ETag == "" || created.SchemaID != childID ||
		string(created.Values[code]) != codeValue || string(created.Values[note]) != noteValue {
		t.Fatal("invalid concrete instance receipt")
	}
	query := c.QuerySpec{From: c.Source{SchemaID: rootID}, Select: []string{code}, Page: c.Page{Limit: 10}}
	var exact c.QueryResult
	data.call("POST", "/data/query", query, 200, &exact)
	if len(exact.Data) != 0 || exact.HasMore {
		t.Fatal("exact abstract query included subtype records")
	}
	query.IncludeSubtypes = true
	queryOne := func(browser metadataProcessBrowser) c.Instance {
		t.Helper()
		var result c.QueryResult
		browser.call("POST", "/data/query", query, 200, &result)
		if len(result.Data) != 1 || result.HasMore || result.Data[0].ID != created.ID || result.Data[0].SchemaID != childID ||
			len(result.Data[0].Values) != len(query.Select) || string(result.Data[0].Values[code]) != codeValue {
			t.Fatal("unexpected subtype query membership or projection")
		}
		return result.Data[0]
	}
	if queryOne(data).ETag != created.ETag {
		t.Fatal("subtype query lost the original instance ETag")
	}
	reader, readerData, roleID := dataServerProcessReader(t, admin, data.origin, child.Definition, query)
	// Measure the complete loopback request under a limited user. Include
	// JSON, Cookie/CSRF, session and policy evaluation and the result check.
	sample := func() time.Duration {
		start := time.Now()
		if queryOne(readerData).ETag != created.ETag {
			t.Fatal("reader did not receive the authorized instance")
		}
		return time.Since(start)
	}
	for range 10 {
		sample()
	}
	samples := make([]time.Duration, 100)
	for i := range samples {
		samples[i] = sample()
	}
	slices.Sort(samples)
	t.Logf("samples=100 rows=1 p50_ns=%d p95_ns=%d p99_ns=%d", samples[49], samples[94], samples[98])
	write.IdempotencyKey = c.NewID()
	readerData.call("POST", instances, write, 403, nil)

	// Add a required inherited field after the child already has a row.
	added := c.Property{ID: c.NewID(), Name: "资料状态", DataType: "string", Required: true, Default: json.RawMessage(`"已收录"`)}
	publishDataServerFamily(t, admin, root, child, added)
	queryOne(readerData)
	query.Select = append(query.Select, added.ID)
	var forbidden c.Error
	readerData.call("POST", "/data/query", query, 403, &forbidden)
	if forbidden.Code != "forbidden_field" {
		t.Fatal("expected column authorization to reject the new inherited field")
	}

	checkStored := func() string {
		t.Helper()
		var saved c.Instance
		data.call("GET", instances+"/"+url.PathEscape(created.ID), nil, 200, &saved)
		row := queryOne(data)
		if saved.ID != created.ID || saved.SchemaID != childID || saved.ETag == "" || saved.ETag == created.ETag ||
			saved.ETag != row.ETag || string(saved.Values[code]) != codeValue || string(saved.Values[note]) != noteValue ||
			string(saved.Values[added.ID]) != string(added.Default) || string(row.Values[added.ID]) != string(added.Default) {
			t.Fatal("family backfill or concrete record readback mismatch")
		}
		return saved.ETag
	}
	before := checkStored()
	restartData()
	if checkStored() != before {
		t.Fatal("Data restart changed the persisted instance ETag")
	}
	semantic := verifyDataServerSemantic(t, admin, data, readerData, roleID, publish)
	reader.logout()
	readerData.call("POST", "/data/semantic-search", semantic, 401, nil)
	readerData.call("POST", "/data/knowledge/ask", semantic, 401, nil)

	// Data retains a copy of the original authentication headers. The same
	// request that just succeeded must fail after Metadata revokes the session.
	admin.logout()
	data.call("POST", "/data/query", query, 401, nil)
}

func dataServerProcessReader(t *testing.T, admin metadataProcessBrowser, dataOrigin string, child c.Definition, query c.QuerySpec) (metadataProcessBrowser, metadataProcessBrowser, string) {
	var role c.Role
	admin.call("POST", "/metadata/admin/roles", c.RoleInput{Name: "资料编号只读"}, 201, &role)
	login := c.LoginRequest{Tenant: child.TenantID, Username: "reader-" + c.NewID(), Password: rand.Text()}
	var user c.User
	admin.call("POST", "/metadata/admin/users", c.UserInput{Username: login.Username, DisplayName: "资料读者",
		Password: login.Password, Enabled: true, RoleIDs: []string{role.ID}}, 201, &user)
	reader := metadataProcessBrowser{t: t, client: admin.client, origin: admin.origin}
	var session c.Session
	cookies := reader.call("POST", "/metadata/auth/login", login, 200, &session)
	if len(cookies) != 1 || cookies[0].Name != admin.cookie.Name || !cookies[0].HttpOnly || cookies[0].Value == "" ||
		session.CSRFToken == "" || session.User.Administrator || user.ID == "" || session.User.ID != user.ID || session.User.TenantID != login.Tenant {
		t.Fatal("invalid limited reader session")
	}
	reader.cookie, reader.csrf = cookies[0], session.CSRFToken
	data := reader
	data.origin = dataOrigin
	data.call("POST", "/data/query", query, 403, nil)

	// Grant the same live session only the inherited field on both types.
	var policy, draft c.PolicyRecord
	admin.call("GET", "/metadata/admin/policy", nil, 200, &policy)
	for _, id := range []string{query.From.SchemaID, child.ID} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{
			ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.query", ResourceID: id, ReadFields: query.Select,
		})
	}
	admin.callIfMatch("PUT", "/metadata/admin/policy", policy.ETag, policy.Current, &draft)
	data.call("POST", "/data/query", query, 403, nil)
	admin.callIfMatch("POST", "/metadata/admin/policy/publish", draft.ETag, nil, nil)
	return reader, data, role.ID
}

func publishDataServerFamily(t *testing.T, admin metadataProcessBrowser, root, child c.CurrentDefinition, added c.Property) {
	path := "/metadata/definitions/" + url.PathEscape(root.Definition.ID)
	changed := root.Definition
	schema := *changed.Schema
	schema.Properties = append(schema.Properties, added)
	changed.Schema = &schema
	var draft c.CurrentDefinition
	admin.callIfMatch("PUT", path+"/draft", root.ETag, changed, &draft)
	var preview c.SchemaFamilyPreview
	admin.callIfMatch("POST", path+"/family-preview", draft.ETag, nil, &preview)
	if preview.RootID != root.Definition.ID || preview.ETag == "" || len(preview.Members) != 2 {
		t.Fatal("incomplete family preview")
	}
	var publication c.SchemaFamilyPublication
	admin.callIfMatch("POST", path+"/family-publish", draft.ETag, c.SchemaFamilyPublishRequest{PlanETag: preview.ETag}, &publication)
	if publication.Status != "succeeded" || publication.ID == "" || publication.RootID != root.Definition.ID ||
		publication.PlanETag != preview.ETag || len(publication.Members) != 2 {
		t.Fatal("family publication did not complete the previewed plan")
	}
	for _, member := range []c.CurrentDefinition{root, child} {
		var current c.CurrentDefinition
		admin.call("GET", "/metadata/definitions/"+url.PathEscape(member.Definition.ID), nil, 200, &current)
		if current.Status != "active" || current.Definition.ID != member.Definition.ID || current.Definition.Schema == nil ||
			current.ETag == "" || current.ETag == member.ETag {
			t.Fatal("family publication did not switch both definitions")
		}
		matches := func(result c.SchemaFamilyMemberResult) bool {
			return result.DefinitionID == member.Definition.ID && result.PreviousETag == member.ETag && result.ETag == current.ETag
		}
		if !slices.ContainsFunc(preview.Members, matches) || !slices.ContainsFunc(publication.Members, matches) {
			t.Fatal("family member does not match preview and publication")
		}
		if !slices.ContainsFunc(current.Definition.Schema.Properties, func(field c.Property) bool {
			return field.ID == added.ID && (member.Definition.ID == root.Definition.ID || field.InheritedFrom == root.Definition.ID)
		}) {
			t.Fatal("family publication lost the appended field or its provenance")
		}
	}
}
