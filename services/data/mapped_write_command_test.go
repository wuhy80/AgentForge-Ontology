package data

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLMappedWriteCommand(t *testing.T) {
	binary := os.Getenv("ONTOLOGY_TEST_DATA_BINARY")
	dsn := os.Getenv("DATA_POSTGRES_MANAGED_TEST_DSN")
	if binary == "" || dsn == "" {
		t.Skip("set ONTOLOGY_TEST_DATA_BINARY and DATA_POSTGRES_MANAGED_TEST_DSN for the isolated command suite")
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal("invalid Data command path")
	}
	if info, err := os.Stat(binary); err != nil || !info.Mode().IsRegular() {
		t.Fatal("expected a local Data executable")
	}
	platform := mappedTestSourceInput(t, "postgresql", dsn, "")
	if platform.Host != "127.0.0.1" || platform.Port == 0 || !strings.HasPrefix(platform.Database, "security_") {
		t.Fatal("expected an isolated loopback PostgreSQL platform")
	}

	// Run serially. A dedicated source has exactly one registered owner.
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			for _, isolation := range []string{"dedicated", "column"} {
				t.Run(isolation, func(t *testing.T) {
					key := mappedWriteSourceKey(t, driver, isolation)
					source := mappedTestSourceInput(t, driver, os.Getenv(key), "")
					if source.Host != "127.0.0.1" || source.Port == 0 || !strings.HasPrefix(source.Database, "security_") || source.Database == platform.Database {
						t.Fatalf("expected a separate isolated loopback source in %s", key)
					}
					f := newMappedWritePlatformFixture(t, "postgresql", driver, isolation, "")
					f.publishMappedWriteHTTP()
					f.checkMappedWriteCommand(binary, dsn)
				})
			}
		})
	}
}

func (f *mappedWriteFixture) checkMappedWriteCommand(binary, dsn string) {
	t := f.t
	tenant, schema := f.source.TenantID, f.current.Definition.ID
	rules := fmt.Sprintf(`[{"cidr":"127.0.0.1/32","ports":[%d],"allowInsecureTLS":true}]`, f.source.Port)
	dir := t.TempDir()
	run := func(tenantID, network, wantCode string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "-initialize-mapped-writes", "-tenant", tenantID, "-schema", schema)
		cmd.Dir = dir
		// No inherited service settings, proxy, source DSNs or alternate platform.
		cmd.Env = []string{
			"ONTOLOGY_DATA_DB_DRIVER=postgresql",
			"ONTOLOGY_DATA_POSTGRES_DSN=" + dsn,
			"ONTOLOGY_METADATA_URL=" + f.cfg.MetadataURL,
			"ONTOLOGY_SERVICE_TOKEN=" + f.cfg.ServiceToken,
			"ONTOLOGY_CURSOR_SECRET=" + f.cfg.CursorSecret,
			"ONTOLOGY_DATA_SOURCE_KEY=" + f.cfg.DataSourceKey,
			"ONTOLOGY_SOURCE_NETWORK_RULES=" + network,
		}
		output, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			t.Fatal("Data initialization command timed out")
		}
		// Never echo subprocess output. Only the timestamp and a known error
		// code may be logged, even when a database driver returns an error.
		if wantCode == "" {
			if err != nil || len(output) != 0 {
				t.Fatal("expected successful, quiet Data initialization")
			}
			return
		}
		var exit *exec.ExitError
		parts := strings.Fields(string(output))
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(parts) != 3 || parts[2] != "来源写入初始化失败（"+wantCode+"）" {
			t.Fatalf("expected a safe initialization failure with code %s", wantCode)
		}
		if _, err := time.Parse(time.DateTime, strings.ReplaceAll(parts[0], "/", "-")+" "+parts[1]); err != nil {
			t.Fatal("unexpected output before the initialization failure")
		}
	}

	const amount = "9007199254740993.1234"
	request := c.WriteRequest{Values: f.values("same-key", amount), IdempotencyKey: "cli-create"}
	f.checkMappedCapabilities(false, "mapped_write_not_initialized")
	f.requireStatus(f.request("POST", f.base(), request, ""), 422)

	// Use the fixture's Metadata server, including the tenant and service
	// headers. A rejected command must not install source controls.
	before := f.mappedCommandSourceTableCount()
	run(tenant+"-other", rules, "not_found")
	run(tenant, "", "source_network_denied")
	reject := func(current c.CurrentDefinition, code string) {
		t.Helper()
		f.mu.Lock()
		f.extra = map[string]c.CurrentDefinition{schema: current}
		f.mu.Unlock()
		run(tenant, rules, code)
		f.mu.Lock()
		f.extra = nil
		f.mu.Unlock()
	}
	disabled := f.current
	disabled.Status = "disabled"
	reject(disabled, "definition_unavailable")
	split := cloneMigrationDefinition(f.current.Definition)
	m := split.Schema.Properties[2].Mapping
	m.Table, m.KeyColumn, m.TenantColumn = "other_table", "id", split.Schema.StorageBinding.TenantColumn
	reject(c.CurrentDefinition{Definition: split, ETag: digest(split), Status: "active"}, "mapped_writes_unsupported")
	stale := f.current
	stale.Definition.Name += "已变更"
	stale.ETag = digest(stale.Definition)
	reject(stale, "mapping_unavailable")
	if f.mappedCommandSourceTableCount() != before {
		t.Fatal("rejected initialization changed the source catalog")
	}
	f.checkMappedCapabilities(false, "mapped_write_not_initialized")

	run(tenant, rules, "")
	f.checkMappedCapabilities(true, "")
	created := f.request("POST", f.base(), request, "")
	f.requireStatus(created, 201)
	row := mutationDecode[c.Instance](t, created)
	if !uuidPattern.MatchString(row.ID) || row.SchemaID != schema || string(row.Values[f.amount]) != strconvQuote(amount) {
		t.Fatal("mapped create lost its identity or decimal precision")
	}
	// Replaying the command must preserve both the stored row's signing
	// key and the original source transaction's idempotency receipt.
	run(tenant, rules, "")
	stored := f.readMappedWriteRow(row.ID)
	replay := f.request("POST", f.base(), request, "")
	f.requireStatus(replay, 200)
	again := mutationDecode[c.Instance](t, replay)
	if stored.ETag != row.ETag || again.ID != row.ID || again.ETag != row.ETag {
		t.Fatal("command replay changed the row or receipt")
	}
	f.updateAndDeleteMappedRow(row)

	// Initialization may never reopen a gate blocked by a publication.
	block := sourceControlSQL(f.source.Driver, "UPDATE af_source_write_gates SET status='blocked' WHERE tenant_id=? AND schema_id=?")
	if _, err := f.db.ExecContext(f.ctx, block, tenant, schema); err != nil {
		t.Fatal("could not block the fixture source gate")
	}
	run(tenant, rules, "mapped_write_recovery_required")
	f.checkMappedCapabilities(false, "mapped_write_not_initialized")
}

func (f *mappedWriteFixture) mappedCommandSourceTableCount() int {
	f.t.Helper()
	query := "SELECT count(*) FROM information_schema.tables WHERE table_schema=DATABASE()"
	if f.source.Driver == "postgresql" {
		query = "SELECT count(*) FROM information_schema.tables WHERE table_schema='public'"
	}
	var count int
	if err := f.db.QueryRowContext(f.ctx, query).Scan(&count); err != nil {
		f.t.Fatal("could not inspect the isolated source catalog")
	}
	return count
}
