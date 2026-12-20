package integration_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mysql "github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	data "github.com/wuhy80/AgentForge-Ontology/services/data"
	"github.com/wuhy80/AgentForge-Ontology/services/execution"
	metadata "github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

const backupDatabasePrefix = "security_backup_"

var backupDatabases = []string{backupDatabasePrefix + "metadata", backupDatabasePrefix + "data", backupDatabasePrefix + "execution", backupDatabasePrefix + "source"}

type backupSecrets struct {
	Password, SourceKey, CursorKey, ServiceKey string
	Port                                       int
}

func backupCommand(t *testing.T, ctx context.Context, secrets backupSecrets, input io.Reader, output io.Writer, args ...string) {
	t.Helper()
	command := exec.CommandContext(ctx, "docker", args...)
	command.Env = append(os.Environ(), "MYSQL_ROOT_PASSWORD="+secrets.Password)
	command.Stdin, command.Stdout = input, output
	var diagnostics bytes.Buffer
	command.Stderr = &diagnostics
	if err := command.Run(); err != nil {
		// Docker/MySQL diagnostics may include the statement or environment.
		t.Fatalf("backup fixture Docker operation %s failed (%T); sensitive diagnostics withheld", args[0], err)
	}
}

func backupOpenDB(t *testing.T, ctx context.Context, secrets backupSecrets, database string) *sql.DB {
	t.Helper()
	if database != "" && !strings.HasPrefix(database, backupDatabasePrefix) {
		t.Fatal("backup fixture refuses a non-isolated database")
	}
	cfg := mysql.Config{User: "root", Passwd: secrets.Password, Net: "tcp", Addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(secrets.Port)), DBName: database, ParseTime: true, AllowNativePasswords: true}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal("could not configure isolated backup database")
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(6)
	db.SetMaxIdleConns(2)
	deadline := time.Now().Add(2 * time.Minute)
	for {
		if err = db.PingContext(ctx); err == nil {
			return db
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			_ = db.Close()
			t.Fatal("isolated backup MySQL did not become ready")
		}
		time.Sleep(300 * time.Millisecond)
	}
}

type backupTableProof struct {
	Rows       int    `json:"rows"`
	Hash       string `json:"hash"`
	SchemaHash string `json:"schemaHash"`
}

// SHOW CREATE TABLE can change implicit CHARACTER SET clauses into explicit
// ones after mysqldump/import. Compare the actual catalog semantics instead.
func backupSchemaHash(t *testing.T, ctx context.Context, db *sql.DB, database, table string) string {
	t.Helper()
	var catalogs [][][][]byte
	for _, query := range []string{
		`SELECT ENGINE,ROW_FORMAT,TABLE_COLLATION,CREATE_OPTIONS,TABLE_COMMENT,AUTO_INCREMENT
 FROM information_schema.tables WHERE table_schema=? AND table_name=?`,
		`SELECT COLUMN_NAME,ORDINAL_POSITION,COLUMN_TYPE,IS_NULLABLE,COLUMN_DEFAULT,EXTRA,
 CHARACTER_SET_NAME,COLLATION_NAME,COLUMN_COMMENT
 FROM information_schema.columns WHERE table_schema=? AND table_name=? ORDER BY ORDINAL_POSITION`,
		`SELECT INDEX_NAME,NON_UNIQUE,SEQ_IN_INDEX,COLUMN_NAME,COLLATION,SUB_PART,INDEX_TYPE,IS_VISIBLE,EXPRESSION,INDEX_COMMENT
 FROM information_schema.statistics WHERE table_schema=? AND table_name=? ORDER BY INDEX_NAME,SEQ_IN_INDEX`,
		`SELECT c.CONSTRAINT_NAME,c.CONSTRAINT_TYPE,c.ENFORCED,k.CHECK_CLAUSE
 FROM information_schema.table_constraints c LEFT JOIN information_schema.check_constraints k
 ON k.CONSTRAINT_SCHEMA=c.CONSTRAINT_SCHEMA AND k.CONSTRAINT_NAME=c.CONSTRAINT_NAME
 WHERE c.table_schema=? AND c.table_name=? ORDER BY c.CONSTRAINT_NAME`,
		`SELECT CONSTRAINT_NAME,COLUMN_NAME,ORDINAL_POSITION,POSITION_IN_UNIQUE_CONSTRAINT,
 REFERENCED_TABLE_SCHEMA,REFERENCED_TABLE_NAME,REFERENCED_COLUMN_NAME
 FROM information_schema.key_column_usage WHERE table_schema=? AND table_name=? ORDER BY CONSTRAINT_NAME,ORDINAL_POSITION`,
		`SELECT CONSTRAINT_NAME,UNIQUE_CONSTRAINT_SCHEMA,UNIQUE_CONSTRAINT_NAME,MATCH_OPTION,UPDATE_RULE,DELETE_RULE,REFERENCED_TABLE_NAME
 FROM information_schema.referential_constraints WHERE constraint_schema=? AND table_name=? ORDER BY CONSTRAINT_NAME`,
	} {
		rows, err := db.QueryContext(ctx, query, database, table)
		if err != nil {
			t.Fatal("backup schema inventory failed")
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal("backup schema columns invalid")
		}
		var entries [][][]byte
		for rows.Next() {
			values := make([][]byte, len(columns))
			pointers := make([]any, len(values))
			for index := range values {
				pointers[index] = &values[index]
			}
			if rows.Scan(pointers...) != nil {
				t.Fatal("backup schema row invalid")
			}
			entries = append(entries, values)
		}
		if rows.Err() != nil || rows.Close() != nil {
			t.Fatal("backup schema inventory incomplete")
		}
		catalogs = append(catalogs, entries)
	}
	// information_schema preserves the original literal charset introducers,
	// whereas SHOW CREATE renders the server's canonical generated expressions
	// (for example status comparisons coerced to the ASCII column charset).
	quoteID := func(value string) string { return "`" + strings.ReplaceAll(value, "`", "``") + "`" }
	var tableName, declaration string
	if db.QueryRowContext(ctx, "SHOW CREATE TABLE "+quoteID(database)+"."+quoteID(table)).Scan(&tableName, &declaration) != nil || tableName != table {
		t.Fatal("backup generated expression inventory failed")
	}
	var generated [][][]byte
	for _, line := range strings.Split(declaration, "\n") {
		if prefix, expression, found := strings.Cut(line, " GENERATED ALWAYS AS "); found {
			column, _, _ := strings.Cut(strings.TrimSpace(prefix), " ")
			generated = append(generated, [][]byte{[]byte(column), []byte(expression)})
		}
	}
	catalogs = append(catalogs, generated)
	raw, _ := json.Marshal(catalogs)
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

// Hash every table, including identity, plans, receipts, outbox and source
// controls. Values never leave this helper except as irreversible hashes.
func backupProof(t *testing.T, ctx context.Context, db *sql.DB) map[string]backupTableProof {
	t.Helper()
	proof := map[string]backupTableProof{}
	for _, database := range backupDatabases {
		rows, err := db.QueryContext(ctx, "SELECT table_name FROM information_schema.tables WHERE table_schema=? AND table_type='BASE TABLE' ORDER BY table_name", database)
		if err != nil {
			t.Fatal("backup table inventory failed")
		}
		var tables []string
		for rows.Next() {
			var table string
			if rows.Scan(&table) != nil {
				t.Fatal("backup table inventory invalid")
			}
			tables = append(tables, table)
		}
		if rows.Err() != nil {
			t.Fatal("backup table inventory incomplete")
		}
		_ = rows.Close()
		for _, table := range tables {
			quoteID := func(value string) string { return "`" + strings.ReplaceAll(value, "`", "``") + "`" }
			schemaHash := backupSchemaHash(t, ctx, db, database, table)
			contents, err := db.QueryContext(ctx, "SELECT * FROM "+quoteID(database)+"."+quoteID(table))
			if err != nil {
				t.Fatal("backup table read failed")
			}
			columns, _ := contents.Columns()
			var rowHashes []string
			for contents.Next() {
				values := make([][]byte, len(columns))
				pointers := make([]any, len(values))
				for index := range values {
					pointers[index] = &values[index]
				}
				if contents.Scan(pointers...) != nil {
					t.Fatal("backup row proof invalid")
				}
				raw, _ := json.Marshal(values)
				hash := sha256.Sum256(raw)
				rowHashes = append(rowHashes, hex.EncodeToString(hash[:]))
			}
			if contents.Err() != nil {
				t.Fatal("backup row proof incomplete")
			}
			_ = contents.Close()
			sort.Strings(rowHashes)
			raw, _ := json.Marshal(rowHashes)
			hash := sha256.Sum256(raw)
			proof[database+"."+table] = backupTableProof{len(rowHashes), hex.EncodeToString(hash[:]), schemaHash}
		}
	}
	return proof
}

type backupRunner struct {
	*execution.DockerRunner
	dataCalls, pureCalls atomic.Int32
}

func (r *backupRunner) Run(ctx context.Context, runtime *c.ScriptRuntime, input map[string]json.RawMessage, image string) (map[string]json.RawMessage, error) {
	r.pureCalls.Add(1)
	return r.DockerRunner.Run(ctx, runtime, input, image)
}

func (r *backupRunner) RunWithData(ctx context.Context, runtime *c.ScriptRuntime, input map[string]json.RawMessage, image string) (c.ScriptExecutionResult, error) {
	r.dataCalls.Add(1)
	return r.DockerRunner.RunWithData(ctx, runtime, input, image)
}

type backupLossClient struct {
	*execution.RemoteDataTransactions
	lose atomic.Bool
}

func (b *backupLossClient) Execute(ctx context.Context, request c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
	result, err := b.RemoteDataTransactions.Execute(ctx, request)
	if err == nil && result.Committed && !request.Lookup && b.lose.CompareAndSwap(true, false) {
		return c.WriteTransactionResult{}, errors.New("backup drill lost acknowledgement after real Data commit")
	}
	return result, err
}

type backupServices struct {
	t                     *testing.T
	engines               []*storage.Engine
	accounts              *identity.Store
	meta, data, execution *httptest.Server
	client                *http.Client
	transport             *http.Transport
	runner                *backupRunner
	loss                  *backupLossClient
	dataConfig            data.Config
	executionConfig       execution.Config
	closeOnce             sync.Once
}

func startBackupServices(t *testing.T, ctx context.Context, secrets backupSecrets, opa string, migrate bool) *backupServices {
	t.Helper()
	b := &backupServices{t: t}
	t.Cleanup(b.close)
	for _, database := range backupDatabases[:3] {
		cfg := mysql.Config{User: "root", Passwd: secrets.Password, Net: "tcp", Addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(secrets.Port)), DBName: database, ParseTime: true, AllowNativePasswords: true}
		engine, err := storage.Open(ctx, storage.Config{Driver: "mysql", DSN: cfg.FormatDSN(), MaxOpen: 8, MaxIdle: 2})
		if err != nil {
			t.Fatal("open isolated backup service store")
		}
		b.engines = append(b.engines, engine)
	}
	if migrate {
		for index, set := range []struct {
			name string
			list []storage.Migration
		}{{"metadata", append(append([]storage.Migration{}, metadata.Migrations...), identity.Migrations...)}, {"data", data.Migrations}, {"execution", execution.Migrations}} {
			if storage.Migrate(ctx, b.engines[index].DB(), set.name, set.list) != nil {
				t.Fatal("explicit isolated backup platform migration failed")
			}
		}
	}
	b.accounts = identity.NewStore(b.engines[0].DB(), &platform.OPAAuthorizer{URL: opa}, executionOrigin)
	metaMux, executionMux := http.NewServeMux(), http.NewServeMux()
	b.meta = httptest.NewTLSServer(platform.ProtectSessionRoutes(secrets.ServiceKey, true, b.accounts, metaMux))
	b.execution = httptest.NewTLSServer(executionMux)
	roots := x509.NewCertPool()
	roots.AddCert(b.meta.Certificate())
	roots.AddCert(b.execution.Certificate())
	b.transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	b.client = &http.Client{Transport: b.transport, Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	network, err := data.ParseSourceNetworkPolicy(fmt.Sprintf(`[{"cidr":"127.0.0.1/32","ports":[%d],"allowInsecureTLS":true}]`, secrets.Port))
	if err != nil {
		t.Fatal(err)
	}
	b.dataConfig = data.Config{Engine: b.engines[1], Authorizer: b.accounts, SessionChecker: b.accounts, MetadataURL: b.meta.URL, ExecutionURL: b.execution.URL, ServiceToken: secrets.ServiceKey, CursorSecret: secrets.CursorKey, DataSourceKey: secrets.SourceKey, SourceNetworkPolicy: network, HTTPClient: b.client}
	b.data = httptest.NewTLSServer(platform.ProtectSessionRoutes(secrets.ServiceKey, false, b.accounts, data.NewHandler(b.dataConfig)))
	roots.AddCert(b.data.Certificate())
	metaMux.Handle("/metadata/auth/", b.accounts.NewHandler())
	metaMux.Handle("/metadata/admin/", b.accounts.NewHandler())
	metaMux.Handle("/", metadata.NewHandler(metadata.Config{Engine: b.engines[0], Authorizer: b.accounts, SessionChecker: b.accounts, CallablePolicyReferences: b.accounts, DataURL: b.data.URL, ExecutionURL: b.execution.URL, ServiceToken: secrets.ServiceKey, HTTPClient: b.client}))
	image := os.Getenv("ONTOLOGY_PYTHON_IMAGE")
	if image == "" {
		image = "python:3.12-alpine"
	}
	b.runner = &backupRunner{DockerRunner: &execution.DockerRunner{Isolation: "trusted", Image: image, Binary: os.Getenv("ONTOLOGY_DOCKER_BINARY")}}
	if _, err := b.runner.Ready(ctx); err != nil {
		t.Fatal("backup trusted Python runner unavailable")
	}
	b.loss = &backupLossClient{RemoteDataTransactions: &execution.RemoteDataTransactions{URL: b.data.URL, ServiceToken: secrets.ServiceKey, Client: b.client}}
	b.executionConfig = execution.Config{ExternalWorkers: true, Store: &execution.SQLStore{DB: b.engines[2].DB()}, Authorizer: b.accounts, SessionChecker: b.accounts, Metadata: &execution.RemoteMetadata{URL: b.meta.URL, ServiceToken: secrets.ServiceKey, Client: b.client}, Runner: b.runner, DataTransactions: b.loss, ServiceToken: secrets.ServiceKey, MaxConcurrent: 1}
	executionMux.Handle("/", platform.ProtectSessionRoutes(secrets.ServiceKey, false, b.accounts, execution.NewHandler(b.executionConfig)))
	return b
}

func (b *backupServices) close() {
	b.closeOnce.Do(func() {
		for _, server := range []*httptest.Server{b.execution, b.data, b.meta} {
			if server != nil {
				server.Close()
			}
		}
		if b.transport != nil {
			b.transport.CloseIdleConnections()
		}
		for _, engine := range b.engines {
			_ = engine.Close()
		}
	})
}

func validateBackupOPA(raw string) error {
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint == nil {
		return fmt.Errorf("backup drill requires a loopback OPA URL")
	}
	ip := net.ParseIP(endpoint.Hostname())
	if (endpoint.Scheme != "http" && endpoint.Scheme != "https") || ip == nil || !ip.IsLoopback() || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return fmt.Errorf("backup drill requires an explicit loopback OPA origin without credentials")
	}
	return nil
}

func TestDockerBackupRestoreConfiguration(t *testing.T) {
	for _, endpoint := range []string{"", "http://192.0.2.1:8181", "http://user:secret@127.0.0.1:8181", "file:///tmp/opa", "http://127.0.0.1:8181/path", "http://127.0.0.1:8181?token=value"} {
		if validateBackupOPA(endpoint) == nil {
			t.Fatal("accepted unsafe backup OPA configuration")
		}
	}
	for _, endpoint := range []string{"http://127.0.0.1:28181", "https://[::1]:8181/"} {
		if validateBackupOPA(endpoint) != nil {
			t.Fatal("rejected explicit loopback OPA configuration")
		}
	}
}

func (b *backupServices) login(tenant, username, password string) *executionHTTP {
	user := &executionHTTP{t: b.t, client: b.client}
	var session c.Session
	header := user.request("POST", b.meta.URL+"/metadata/auth/login", c.LoginRequest{Tenant: tenant, Username: username, Password: password}, nil, 200, &session)
	response := http.Response{Header: header}
	user.cookies, user.csrf = response.Cookies(), session.CSRFToken
	return user
}

// Exercise an acknowledged restore, a pending field restore and a deleted
// record. Keep the original revision, precondition and idempotency key.
type backupHistoryCase struct {
	path, record, revision, etag string
	intent                       c.RecordHistoryRestoreRequest
	frozen                       c.RecordHistoryPage
}

func (h backupHistoryCase) precondition() map[string]string {
	if h.frozen.Deleted {
		return map[string]string{"If-None-Match": "*"}
	}
	return map[string]string{"If-Match": strconv.Quote(h.etag)}
}

func (h backupHistoryCase) restore(t *testing.T, admin *executionHTTP, base string, replay bool) string {
	t.Helper()
	var result c.RecordHistoryRestoreResult
	admin.request("POST", base+h.path+"/"+h.revision+"/restore", h.intent, h.precondition(), 200, &result)
	if result.Replayed != replay || result.Recreated != h.frozen.Deleted || result.RestoredRevisionID != h.revision ||
		result.Instance.ID != h.record || result.Instance.ETag == "" || string(result.Instance.Values[h.intent.FieldIDs[0]]) != `"9007199254740993.10"` {
		t.Fatal("history restore changed identity, exact amount or replay status")
	}
	return result.Instance.ETag
}

func freezeBackupHistory(t *testing.T, admin *executionHTTP, base string, query c.QuerySpec, code, amount string) []backupHistoryCase {
	t.Helper()
	var rows c.QueryResult
	admin.request("POST", base+"/data/query", query, nil, 200, &rows)
	if len(rows.Data) != 2 {
		t.Fatal("expected the two objects created by the first transaction")
	}
	var cases []backupHistoryCase
	instances := "/data/schemas/" + query.From.SchemaID + "/instances"
	for i, row := range rows.Data {
		path := instances + "/" + row.ID
		h := backupHistoryCase{path: path + "/history", record: row.ID,
			intent: c.RecordHistoryRestoreRequest{FieldIDs: []string{amount}, IdempotencyKey: c.NewID()}}
		var original c.RecordHistoryPage
		admin.request("GET", base+h.path, nil, nil, 200, &original)
		if len(original.Data) != 1 || original.Data[0].Operation != c.RecordHistoryCreate || original.CurrentETag == "" {
			t.Fatal("transaction did not leave exactly one creation revision")
		}
		h.revision = original.Data[0].ID
		var changed c.Instance
		admin.request("PATCH", base+path, c.WriteRequest{Values: map[string]json.RawMessage{amount: raw("0.02")}},
			map[string]string{"If-Match": strconv.Quote(original.CurrentETag)}, 200, &changed)
		h.etag = changed.ETag
		want := 2
		if i == 0 {
			h.restore(t, admin, base, false)
			want++
		}
		admin.request("GET", base+h.path, nil, nil, 200, &h.frozen)
		if len(h.frozen.Data) != want || h.frozen.HasMore || h.frozen.Data[want-2].Operation != c.RecordHistoryUpdate ||
			(i == 0 && h.frozen.Data[0].Operation != c.RecordHistoryRestore) {
			t.Fatal("unexpected revision sequence before backup")
		}
		cases = append(cases, h)
	}
	var extra c.Instance
	admin.request("POST", base+instances, c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{
		code: raw("history-only"), amount: raw("9007199254740993.10"),
	}}, nil, 201, &extra)
	path := instances + "/" + extra.ID
	admin.request("DELETE", base+path, nil, map[string]string{"If-Match": strconv.Quote(extra.ETag)}, 204, nil)
	deleted := backupHistoryCase{path: path + "/history", record: extra.ID,
		intent: c.RecordHistoryRestoreRequest{FieldIDs: []string{amount, code}, IdempotencyKey: c.NewID()}}
	admin.request("GET", base+deleted.path, nil, nil, 200, &deleted.frozen)
	if !deleted.frozen.Deleted || len(deleted.frozen.Data) != 2 || deleted.frozen.Data[0].Operation != c.RecordHistoryDelete {
		t.Fatal("deletion snapshot missing before backup")
	}
	deleted.revision = deleted.frozen.Data[0].ID
	return append(cases, deleted)
}

func verifyBackupHistory(t *testing.T, admin, reader, foreign *executionHTTP, base string, cases []backupHistoryCase, actor string) {
	t.Helper()
	for _, h := range cases {
		reader.request("GET", base+h.path, nil, nil, 403, nil)
		foreign.request("GET", base+h.path, nil, nil, 404, nil)
		reader.request("POST", base+h.path+"/"+h.revision+"/restore", h.intent, h.precondition(), 403, nil)
		var page c.RecordHistoryPage
		admin.request("GET", base+h.path, nil, nil, 200, &page)
		if !reflect.DeepEqual(page, h.frozen) {
			t.Fatal("restored revision IDs, actors, timestamps or current ETag changed")
		}
		original := page.Data[len(page.Data)-2:]
		if !page.Deleted {
			var update c.RecordHistoryDetail
			admin.request("GET", base+h.path+"/"+original[0].ID, nil, nil, 200, &update)
			if len(update.Changes) != 1 || update.Changes[0].FieldID != h.intent.FieldIDs[0] ||
				string(update.Changes[0].Before) != `"9007199254740993.10"` || string(update.Changes[0].After) != `"0.02"` {
				t.Fatal("restored historical difference lost precision")
			}
		}
		alreadyRestored := page.Data[0].Operation == c.RecordHistoryRestore
		etag := h.restore(t, admin, base, alreadyRestored)
		if h.restore(t, admin, base, true) != etag {
			t.Fatal("restored receipt did not retain the original ETag")
		}
		var final c.RecordHistoryPage
		admin.request("GET", base+h.path, nil, nil, 200, &final)
		if len(final.Data) != 3 || final.HasMore || final.Deleted || final.CurrentETag != etag ||
			final.Data[0].Operation != c.RecordHistoryRestore || final.Data[0].RestoredFrom != h.revision ||
			final.Data[0].ActorID != actor || !reflect.DeepEqual(final.Data[1:], original) ||
			(alreadyRestored && !reflect.DeepEqual(final, page)) {
			t.Fatal("history replay lost or duplicated a revision after import")
		}
		if page.Deleted {
			// Return the auxiliary row to its original deleted state before
			// checking the six business objects produced by the three Actions.
			path := base + strings.TrimSuffix(h.path, "/history")
			var rebuilt c.Instance
			admin.request("GET", path, nil, nil, 200, &rebuilt)
			if rebuilt.ID != h.record || rebuilt.ETag != etag || string(rebuilt.Values[h.intent.FieldIDs[1]]) != `"history-only"` {
				t.Fatal("deleted record was not rebuilt from its pre-delete snapshot")
			}
			admin.request("DELETE", path, nil, map[string]string{"If-Match": strconv.Quote(etag)}, 204, nil)
		}
	}
}

func TestDockerBackupRestoreSessionsPlansAndReceipts(t *testing.T) {
	if os.Getenv("ONTOLOGY_TEST_DOCKER_BACKUP_RESTORE") != "1" {
		t.Skip("set ONTOLOGY_TEST_DOCKER_BACKUP_RESTORE=1 for explicit isolated Docker backup/restore")
	}
	opa := os.Getenv("ONTOLOGY_TEST_OPA_URL")
	if err := validateBackupOPA(opa); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	port := 23320
	if value := os.Getenv("ONTOLOGY_TEST_BACKUP_PORT"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1024 || parsed > 65535 {
			t.Fatal("invalid isolated backup loopback port")
		}
		port = parsed
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal("backup port is already occupied; no existing service was changed")
	}
	_ = listener.Close()
	secrets := backupSecrets{Password: "Backup-" + c.NewID(), SourceKey: c.NewID() + c.NewID(), CursorKey: c.NewID() + c.NewID(), ServiceKey: c.NewID() + c.NewID(), Port: port}
	id := strings.ReplaceAll(c.NewID(), "-", "")[:12]
	original, restored := "af-backup-original-"+id, "af-backup-restored-"+id
	image := "mysql:26.7.0"
	backupCommand(t, ctx, secrets, nil, io.Discard, "image", "inspect", image)
	owned := []string{}
	startContainer := func(name string) {
		backupCommand(t, ctx, secrets, nil, io.Discard, "run", "--pull=never", "-d", "--name", name, "--label", "ontology.backup-drill="+id, "--cpus", "1", "--memory", "768m", "--pids-limit", "256", "-p", fmt.Sprintf("127.0.0.1:%d:3306", port), "-e", "MYSQL_ROOT_PASSWORD", image, "--skip-log-bin")
		owned = append(owned, name)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("backup drill evidence retained in owned containers %s and cache directory; no other containers changed", strings.Join(owned, ","))
			return
		}
		for _, name := range owned {
			cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
			command := exec.CommandContext(cleanupContext, "docker", "rm", "-f", "-v", name)
			err := command.Run()
			cleanupCancel()
			if err != nil {
				t.Error("owned backup test container cleanup failed; evidence retained")
			}
		}
	})
	startContainer(original)
	root := backupOpenDB(t, ctx, secrets, "")
	var version string
	if root.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version) != nil || !strings.HasPrefix(version, "26.7.") {
		t.Fatal("backup drill requires the certified MySQL 26.7 line")
	}
	for _, database := range backupDatabases {
		if _, err := root.ExecContext(ctx, "CREATE DATABASE `"+database+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin"); err != nil {
			t.Fatal("create owned backup test database")
		}
	}
	before := startBackupServices(t, ctx, secrets, opa, true)
	const password = "backup-drill-only-password-123"
	tenant, foreignTenant := "backup-"+c.NewID(), "backup-foreign-"+c.NewID()
	for _, identity := range []string{tenant, foreignTenant} {
		if before.accounts.Bootstrap(ctx, identity, "admin", password) != nil {
			t.Fatal("backup account bootstrap failed")
		}
	}
	admin := before.login(tenant, "admin", password)
	revoked := before.login(tenant, "admin", password)
	admin.request("POST", before.meta.URL+"/metadata/admin/users", c.UserInput{Username: "reader", DisplayName: "还原受限用户", Password: password, Enabled: true}, nil, 201, nil)
	var category, group c.Organization
	admin.request("POST", before.meta.URL+"/metadata/categories", c.Organization{Name: "还原演练"}, nil, 201, &category)
	admin.request("POST", before.meta.URL+"/metadata/groups", c.Organization{Name: "合成数据", CategoryID: category.ID}, nil, 201, &group)
	publish := func(definition c.Definition) c.CurrentDefinition {
		return publishExecutionDefinition(admin, before.meta.URL, category.ID, group.ID, definition)
	}
	approval := freezeBackupApproval(t, before, admin, tenant, password, publish)
	computes := freezeBackupComputations(t, ctx, before, admin, revoked, tenant, publish)
	revoked.request("POST", before.meta.URL+"/metadata/auth/logout", nil, nil, 204, nil)
	model := publish(c.Definition{Kind: c.KindSchema, Name: "备份金额对象", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{Name: "代码", DataType: "string", Required: true}, {Name: "金额", DataType: "decimal", Precision: 25, Scale: 2, Required: true}, {Name: "所属", DataType: "uuid", Nullable: true}}}})
	code, amount, parent := model.Definition.Schema.Properties[0].ID, model.Definition.Schema.Properties[1].ID, model.Definition.Schema.Properties[2].ID
	link := publish(c.Definition{Kind: c.KindLink, Name: "备份对象明细", Link: &c.Link{SourceSchemaID: model.Definition.ID, TargetSchemaID: model.Definition.ID, ForwardName: "明细", ReverseName: "所属对象", Cardinality: "1:N", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	source := fmt.Sprintf("def main(inputs, ctx):\n    ctx.data.create(%q, {%q: inputs['代码']+'-parent', %q: inputs['金额']}, 'parent')\n    ctx.data.create(%q, {%q: inputs['代码']+'-child', %q: inputs['金额']}, 'child', value_refs={%q: {'clientKey':'parent'}})\n    ctx.data.create_link(%q, {'clientKey':'parent'}, {'clientKey':'child'}, 'edge')\n    return {'完成': True}\n", model.Definition.ID, code, amount, model.Definition.ID, code, amount, parent, link.Definition.ID)
	action := publish(c.Definition{Kind: c.KindAction, Name: "备份事务动作", Action: &c.Callable{SideEffects: "dataWrite", DataWrite: []c.DataWriteCapability{{SchemaID: model.Definition.ID, Operations: []string{"create"}}, {LinkID: link.Definition.ID, Operations: []string{"create"}}}, Input: []c.Property{{Name: "代码", DataType: "string", Required: true}, {Name: "金额", DataType: "decimal", Precision: 25, Scale: 2, Required: true}}, Output: []c.Property{{Name: "完成", DataType: "boolean", Required: true}}, Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", Source: source, TimeoutSeconds: 10}}})
	intent := func(value string, async bool) c.InvocationRequest {
		return c.InvocationRequest{DefinitionID: action.Definition.ID, Async: async, Input: map[string]json.RawMessage{action.Definition.Action.Input[0].ID: raw(value), action.Definition.Action.Input[1].ID: raw("9007199254740993.10")}}
	}
	successRequest, pendingRequest, queuedRequest := intent("success", false), intent("uncertain", false), intent("queued", true)
	successKey, pendingKey, queuedKey := c.NewID(), c.NewID(), c.NewID()
	var success, pending, queued c.Invocation
	admin.request("POST", before.execution.URL+"/execution/invocations", successRequest, map[string]string{"Idempotency-Key": successKey}, 201, &success)
	if success.Status != "succeeded" || success.Transaction == nil || !success.Transaction.Committed {
		t.Fatal("successful real transaction evidence missing")
	}
	query := c.QuerySpec{From: c.Source{SchemaID: model.Definition.ID}, Select: []string{code, amount, parent}, Page: c.Page{Limit: 25}}
	history := freezeBackupHistory(t, admin, before.data.URL, query, code, amount)
	before.loss.lose.Store(true)
	admin.request("POST", before.execution.URL+"/execution/invocations", pendingRequest, map[string]string{"Idempotency-Key": pendingKey}, 202, &pending)
	if pending.Status != "committing" || len(pending.Output) != 0 {
		t.Fatal("lost real transaction acknowledgement did not retain committing state")
	}
	admin.request("POST", before.execution.URL+"/execution/invocations", queuedRequest, map[string]string{"Idempotency-Key": queuedKey}, 202, &queued)
	if queued.Status != "queued" || queued.Attempt != 0 || before.runner.dataCalls.Load() != 2 {
		t.Fatal("queued backup task executed before backup")
	}
	// Preserve both an active delegated schedule and a stopped rule. Neither is
	// due during the drill, so restarting the Worker must not add a new task.
	function := publish(c.Definition{Kind: c.KindFunction, Name: "备份周期计算", Function: &c.Callable{
		SideEffects: "none", Output: []c.Property{{Name: "完成", DataType: "boolean", Required: true}},
		Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", Source: "def main(inputs):\n    return {'完成': True}\n", TimeoutSeconds: 10},
	}})
	interval := int64(3600)
	scheduleRequest := c.ScheduleRequest{DefinitionID: function.Definition.ID, DelegationDays: 1, ScheduleTiming: c.ScheduleTiming{EverySeconds: &interval}}
	scheduleKey := map[string]string{"Idempotency-Key": c.NewID()}
	var activeSchedule, stoppedSchedule c.ScheduleSummary
	admin.request("POST", before.execution.URL+"/execution/schedules", scheduleRequest, scheduleKey, 201, &activeSchedule)
	admin.request("POST", before.execution.URL+"/execution/schedules", scheduleRequest, nil, 201, &stoppedSchedule)
	admin.request("DELETE", before.execution.URL+"/execution/schedules/"+stoppedSchedule.ID, nil, nil, 204, nil)
	// Include a real encrypted external source and all of its write controls.
	var external c.DataSource
	admin.request("POST", before.data.URL+"/data/sources", c.DataSourceInput{Name: "备份来源", Driver: "mysql", Host: "127.0.0.1", Port: port, Database: backupDatabases[3], Username: "root", Password: &secrets.Password, TLSMode: "disable", TenantIsolation: "dedicated", Enabled: true}, nil, 201, &external)
	field := c.NewID()
	mapped := publish(c.Definition{Kind: c.KindSchema, Name: "备份来源对象", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", StorageBinding: &c.StorageBinding{DataSourceID: external.ID, Table: "backup_amounts", IDColumn: "id"}, Properties: []c.Property{{ID: field, Name: "金额", DataType: "decimal", Precision: 25, Scale: 2, Required: true, Mapping: &c.PropertyMapping{DataSourceID: external.ID, Column: "amount"}}}}})
	if data.InitializeMappedWrites(ctx, before.dataConfig, tenant, mapped.Definition.ID) != nil {
		t.Fatal("explicit source write initialization failed")
	}
	mappedWrite := c.WriteRequest{IdempotencyKey: "source-create-once", Values: map[string]json.RawMessage{field: raw("9007199254740993.10")}}
	var mappedRow c.Instance
	admin.request("POST", before.data.URL+"/data/schemas/"+mapped.Definition.ID+"/instances", mappedWrite, nil, 201, &mappedRow)
	store := &execution.SQLStore{DB: before.engines[2].DB()}
	var initialUser c.Session
	admin.request("GET", before.meta.URL+"/metadata/auth/session", nil, nil, 200, &initialUser)
	pendingRecord, err := store.FindKey(ctx, tenant, initialUser.User.ID, pendingKey)
	if err != nil || pendingRecord.Transaction == nil || len(pendingRecord.Transaction.Operations) != 2 || len(pendingRecord.Transaction.Links) != 1 {
		t.Fatal("durable prepared plan missing before backup")
	}
	planBytes, _ := json.Marshal(pendingRecord.Transaction)
	planHash := sha256.Sum256(planBytes)
	oldURL := before.data.URL
	before.close()
	if response, err := admin.client.Get(oldURL + "/healthz"); err == nil {
		_ = response.Body.Close()
		t.Fatal("old service remained reachable while taking backup")
	}
	proof := backupProof(t, ctx, root)
	_ = root.Close()
	workspace, err := filepath.Abs(filepath.Join("..", "..", ".cache", "backup-restore-"+id))
	if err != nil || os.MkdirAll(workspace, 0700) != nil {
		t.Fatal("could not create private backup evidence directory")
	}
	configBytes, _ := json.Marshal(secrets)
	if os.WriteFile(filepath.Join(workspace, "config.json"), configBytes, 0600) != nil {
		t.Fatal("could not preserve backup configuration")
	}
	archivePath := filepath.Join(workspace, "databases.sql.gz")
	archive, err := os.OpenFile(archivePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal("could not create backup archive")
	}
	compressed := gzip.NewWriter(archive)
	args := []string{"exec", original, "sh", "-ec", `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysqldump -uroot --single-transaction --quick --hex-blob --routines --triggers --set-gtid-purged=OFF --column-statistics=0 --databases ` + strings.Join(backupDatabases, " ")}
	backupStarted := time.Now()
	backupCommand(t, ctx, secrets, nil, compressed, args...)
	compressErr, closeErr := compressed.Close(), archive.Close()
	if compressErr != nil || closeErr != nil {
		t.Fatal("backup compression did not complete")
	}
	backupElapsed := time.Since(backupStarted)
	archiveBytes, err := os.ReadFile(archivePath)
	if err != nil || len(archiveBytes) == 0 {
		t.Fatal("backup archive is empty")
	}
	archiveHash := sha256.Sum256(archiveBytes)
	evidence, err := json.MarshalIndent(struct {
		MySQLVersion  string                      `json:"mysqlVersion"`
		ArchiveSHA256 string                      `json:"archiveSHA256"`
		Tables        map[string]backupTableProof `json:"tables"`
	}{version, hex.EncodeToString(archiveHash[:]), proof}, "", "  ")
	if err != nil || os.WriteFile(filepath.Join(workspace, "evidence.json"), evidence, 0600) != nil {
		t.Fatal("could not preserve backup table and archive proofs")
	}
	validation, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		t.Fatal("backup gzip header failed")
	}
	if _, err := io.Copy(io.Discard, validation); err != nil || validation.Close() != nil {
		t.Fatal("backup gzip checksum failed")
	}
	backupCommand(t, ctx, secrets, nil, io.Discard, "stop", original)
	startContainer(restored)
	restoreRoot := backupOpenDB(t, ctx, secrets, "")
	var nonSystem int
	if restoreRoot.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name NOT IN ('information_schema','mysql','performance_schema','sys')").Scan(&nonSystem) != nil || nonSystem != 0 {
		t.Fatal("restore target was not empty; refusing import")
	}
	_ = restoreRoot.Close()
	input, _ := gzip.NewReader(bytes.NewReader(archiveBytes))
	restoreStarted := time.Now()
	backupCommand(t, ctx, secrets, input, io.Discard, "exec", "-i", restored, "sh", "-ec", `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot`)
	_ = input.Close()
	configBytes, err = os.ReadFile(filepath.Join(workspace, "config.json"))
	var recoveredSecrets backupSecrets
	if err != nil || json.Unmarshal(configBytes, &recoveredSecrets) != nil || recoveredSecrets != secrets {
		t.Fatal("backup configuration did not round trip")
	}
	restoreRoot = backupOpenDB(t, ctx, recoveredSecrets, "")
	actualProof := backupProof(t, ctx, restoreRoot)
	expectedJSON, _ := json.Marshal(proof)
	actualJSON, _ := json.Marshal(actualProof)
	if !bytes.Equal(expectedJSON, actualJSON) {
		for table, expected := range proof {
			actual, exists := actualProof[table]
			if !exists || actual != expected {
				t.Logf("backup_proof_mismatch table=%s exists=%t rows_equal=%t content_equal=%t schema_equal=%t", table, exists, actual.Rows == expected.Rows, actual.Hash == expected.Hash, actual.SchemaHash == expected.SchemaHash)
			}
		}
		t.Fatal("restored table counts, contents or physical schema differ from frozen backup")
	}
	_ = restoreRoot.Close()
	restoreElapsed := time.Since(restoreStarted)
	after := startBackupServices(t, ctx, recoveredSecrets, opa, false)
	defer after.close()
	fresh := after.login(tenant, "admin", password)
	reader := after.login(tenant, "reader", password)
	foreign := after.login(foreignTenant, "admin", password)
	revoked.client = after.client
	revoked.request("GET", after.meta.URL+"/metadata/auth/session", nil, nil, 401, nil)
	approval.verify(t, after, fresh, reader, foreign, tenant, password)
	t.Log("backup_approval_passed transitions=4 rounds=2 returned=1 approved=1 reminder_notifications=1")
	computes.verifyRestored(t, ctx, after, fresh, reader, foreign, tenant)
	verifyBackupHistory(t, fresh, reader, foreign, after.data.URL, history, initialUser.User.ID)
	reader.request("POST", after.data.URL+"/data/query", query, nil, 403, nil)
	foreign.request("POST", after.data.URL+"/data/query", query, nil, 404, nil)
	var verified c.Invocation
	fresh.request("POST", after.execution.URL+"/execution/invocations", successRequest, map[string]string{"Idempotency-Key": successKey}, 200, &verified)
	if verified.ID != success.ID || verified.Status != "succeeded" || after.runner.dataCalls.Load() != 0 {
		t.Fatal("restored successful invocation replay executed again")
	}
	var user c.Session
	fresh.request("GET", after.meta.URL+"/metadata/auth/session", nil, nil, 200, &user)
	var schedules struct{ Data []c.ScheduleSummary }
	fresh.request("GET", after.execution.URL+"/execution/schedules", nil, nil, 200, &schedules)
	if len(schedules.Data) != 1 || !reflect.DeepEqual(schedules.Data[0], activeSchedule) {
		t.Fatal("restored active schedule changed or stopped schedule became active")
	}
	var scheduleReplay c.ScheduleSummary
	fresh.request("POST", after.execution.URL+"/execution/schedules", scheduleRequest, scheduleKey, 200, &scheduleReplay)
	if !reflect.DeepEqual(scheduleReplay, activeSchedule) {
		t.Fatal("restored schedule replay changed identity, timing or delegation")
	}
	restoredRecord, err := (&execution.SQLStore{DB: after.engines[2].DB()}).FindKey(ctx, tenant, user.User.ID, pendingKey)
	restoredPlan, _ := json.Marshal(restoredRecord.Transaction)
	if err != nil || sha256.Sum256(restoredPlan) != planHash || restoredRecord.Invocation.Status != "committing" || restoredRecord.Invocation.Attempt != pendingRecord.Invocation.Attempt {
		t.Fatal("restored committing plan/attempt changed")
	}
	fresh.request("GET", after.execution.URL+"/execution/invocations/"+pending.ID, nil, nil, 200, &verified)
	if verified.ID != pending.ID || verified.Status != "succeeded" || verified.Transaction == nil || !verified.Transaction.Committed || after.runner.dataCalls.Load() != 0 {
		t.Fatal("restored committing receipt did not recover without running code")
	}
	fresh.request("POST", after.execution.URL+"/execution/invocations", pendingRequest, map[string]string{"Idempotency-Key": pendingKey}, 200, &verified)
	var replayed c.Instance
	fresh.request("POST", after.data.URL+"/data/schemas/"+mapped.Definition.ID+"/instances", mappedWrite, nil, 200, &replayed)
	if replayed.ID != mappedRow.ID || replayed.ETag != mappedRow.ETag || string(replayed.Values[field]) != `"9007199254740993.10"` {
		t.Fatal("restored source credentials/identity/receipt changed original row")
	}
	fresh.request("GET", after.execution.URL+"/execution/invocations/"+queued.ID, nil, nil, 202, &verified)
	if verified.Status != "queued" || verified.Attempt != 0 {
		t.Fatal("restored queued task was not retained unchanged")
	}
	finishWorker := startBackupWorkers(t, ctx, after.dataConfig, &after.executionConfig)
	defer finishWorker()
	for deadline := time.Now().Add(45 * time.Second); ; {
		fresh.requestStatus("GET", after.execution.URL+"/execution/invocations/"+queued.ID, nil, nil, &verified, 200, 202)
		if verified.Status == "succeeded" {
			break
		}
		if time.Now().After(deadline) || verified.Status == "failed" {
			t.Fatal("restored queued task failed to complete")
		}
		time.Sleep(100 * time.Millisecond)
	}
	computes.verifyDelivered(t, ctx, after, fresh, tenant)
	finishWorker()
	if verified.ID != queued.ID || verified.Attempt != 1 || after.runner.dataCalls.Load() != 1 {
		t.Fatal("restored queued task did not execute precisely once")
	}
	fresh.request("POST", after.execution.URL+"/execution/invocations", queuedRequest, map[string]string{"Idempotency-Key": queuedKey}, 200, &verified)
	var page c.QueryResult
	fresh.request("POST", after.data.URL+"/data/query", query, nil, 200, &page)
	if len(page.Data) != 6 {
		t.Fatal("backup recovery duplicated or lost logical business writes")
	}
	parents := make(map[string]string)
	for _, row := range page.Data {
		if string(row.Values[amount]) != `"9007199254740993.10"` {
			t.Fatal("backup recovery lost exact decimal precision")
		}
		var name string
		if json.Unmarshal(row.Values[code], &name) != nil {
			t.Fatal("restored business code invalid")
		}
		if strings.HasSuffix(name, "-parent") {
			parents[strings.TrimSuffix(name, "-parent")] = row.ID
		}
	}
	if len(parents) != 3 {
		t.Fatal("restored parent objects are missing or duplicated")
	}
	for _, row := range page.Data {
		var name, parentID string
		_ = json.Unmarshal(row.Values[code], &name)
		if strings.HasSuffix(name, "-child") && (json.Unmarshal(row.Values[parent], &parentID) != nil || parentID == "" || parents[strings.TrimSuffix(name, "-child")] != parentID) {
			t.Fatal("restored stable object reference no longer points at its original parent")
		}
	}
	var receipts, sourceReceipts, edges int
	if after.engines[1].DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM af_data_transaction_receipts WHERE tenant_id=?", tenant).Scan(&receipts) != nil || receipts != 3 {
		t.Fatal("restored transaction receipts did not remain one per logical write")
	}
	sourceDB := backupOpenDB(t, ctx, secrets, backupDatabases[3])
	defer sourceDB.Close()
	if sourceDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM af_source_write_receipts WHERE tenant_id=?", tenant).Scan(&sourceReceipts) != nil || sourceReceipts != 1 {
		t.Fatal("restored source write receipt was duplicated")
	}
	linkBytes, _ := json.Marshal(link.Definition.ID)
	linkHash := sha256.Sum256(linkBytes)
	if after.engines[1].DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM `af_l_"+hex.EncodeToString(linkHash[:])[:32]+"` WHERE tenant_id=?", tenant).Scan(&edges) != nil || edges != 3 {
		t.Fatal("restored object relations did not remain exactly one per plan")
	}
	t.Logf("backup_restore_passed mysql=%s databases=4 tables=%d archive_bytes=%d archive_sha256=%x backup_s=%.3f import_verify_s=%.3f transaction_receipts=%d source_receipts=%d business_rows=6 managed_edges=%d schedules=2 restored_queued_attempt=1", version, len(proof), len(archiveBytes), archiveHash, backupElapsed.Seconds(), restoreElapsed.Seconds(), receipts, sourceReceipts, edges)
}
