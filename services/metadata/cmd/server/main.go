package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform/modelclient"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	metadata "github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/helpdocs"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/internal/pgmigration"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func run() error {
	migrate := flag.Bool("migrate", false, "显式应用 Metadata 平台迁移后退出")
	bootstrap := flag.Bool("bootstrap-admin", false, "显式初始化首个租户管理员后退出")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	driver := os.Getenv("ONTOLOGY_METADATA_DB_DRIVER")
	if driver == "postgresql" && *migrate && *bootstrap {
		return fmt.Errorf("不能同时指定 -migrate 和 -bootstrap-admin")
	}
	start, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var e *storage.Engine
	var err error
	switch driver {
	case "", "mysql":
		e, err = storage.Open(start, storage.Config{Driver: "mysql", DSN: os.Getenv("ONTOLOGY_MYSQL_DSN"), MaxOpen: 10, MaxIdle: 5})
	case "postgresql":
		e, err = openPostgreSQL(start, os.Getenv("ONTOLOGY_METADATA_POSTGRES_DSN"))
	default:
		return fmt.Errorf("不支持的 Metadata 存储驱动")
	}
	if err != nil {
		return fmt.Errorf("Metadata 存储连接失败: %w", err)
	}
	defer e.Close()
	if *migrate {
		if driver == "postgresql" {
			if err := pgmigration.Migrate(ctx, e); err != nil {
				return fmt.Errorf("Metadata PostgreSQL 显式迁移失败")
			}
			return nil
		}
		migrations := append(append([]storage.Migration{}, metadata.Migrations...), identity.Migrations...)
		return storage.Migrate(ctx, e.DB(), "metadata", migrations)
	}
	if driver == "postgresql" {
		if err := pgmigration.CheckReady(start, e); err != nil {
			return fmt.Errorf("Metadata PostgreSQL 存储未就绪，请检查显式迁移")
		}
	}
	service := os.Getenv("ONTOLOGY_SERVICE_TOKEN")
	if len(service) < 32 {
		return fmt.Errorf("服务凭据须至少32字节")
	}
	if os.Getenv("ONTOLOGY_OPA_URL") == "" || os.Getenv("ONTOLOGY_DATA_URL") == "" {
		return fmt.Errorf("须配置 ONTOLOGY_OPA_URL 与 ONTOLOGY_DATA_URL")
	}
	origin := os.Getenv("ONTOLOGY_PUBLIC_ORIGIN")
	if origin == "" {
		origin = "http://127.0.0.1:5173"
	}
	accounts := identity.NewDatabaseStore(e, &platform.OPAAuthorizer{URL: os.Getenv("ONTOLOGY_OPA_URL"), BearerToken: os.Getenv("ONTOLOGY_OPA_TOKEN")}, origin)
	accounts.SharedGroupMentionAccounts = os.Getenv("ONTOLOGY_SHARED_GROUP_MENTION_ACCOUNTS") == "true"
	contextValues := &platform.RemoteObjectContext{URL: os.Getenv("ONTOLOGY_DATA_URL"), ServiceToken: service}
	accounts.ObjectContext = contextValues.Read
	if err := accounts.ConfigureAdditionalOrigins(strings.Split(os.Getenv("ONTOLOGY_ADDITIONAL_PUBLIC_ORIGINS"), ",")...); err != nil {
		return err
	}
	if err := accounts.ConfigureExternal(os.Getenv("ONTOLOGY_AUTH_ISSUER"), os.Getenv("ONTOLOGY_MCP_RESOURCE")); err != nil {
		return err
	}
	if *bootstrap {
		err := accounts.Bootstrap(ctx, os.Getenv("ONTOLOGY_BOOTSTRAP_TENANT"), os.Getenv("ONTOLOGY_BOOTSTRAP_USERNAME"), os.Getenv("ONTOLOGY_BOOTSTRAP_PASSWORD"))
		if err != nil && driver == "postgresql" {
			return fmt.Errorf("Metadata PostgreSQL 管理员初始化失败")
		}
		return err
	}
	help, err := helpdocs.New(helpdocs.Config{Provider: os.Getenv("ONTOLOGY_HELP_AI_PROVIDER"), BaseURL: os.Getenv("ONTOLOGY_HELP_AI_BASE_URL"), Endpoint: os.Getenv("ONTOLOGY_HELP_AI_ENDPOINT"), Model: os.Getenv("ONTOLOGY_HELP_AI_MODEL"), APIKey: os.Getenv("ONTOLOGY_HELP_AI_API_KEY")})
	if err != nil {
		return err
	}
	var schemaAI *modelclient.Config
	model := modelclient.Config{
		Provider: os.Getenv("ONTOLOGY_SCHEMA_AI_PROVIDER"),
		BaseURL:  os.Getenv("ONTOLOGY_SCHEMA_AI_BASE_URL"),
		Model:    os.Getenv("ONTOLOGY_SCHEMA_AI_MODEL"),
		APIKey:   os.Getenv("ONTOLOGY_SCHEMA_AI_API_KEY"),
	}
	if model != (modelclient.Config{}) {
		if err := modelclient.Validate(model, "chat"); err != nil {
			return fmt.Errorf("建模AI提供商配置无效")
		}
		schemaAI = &model
	}
	app := metadata.NewHandler(metadata.Config{Engine: e, Authorizer: accounts, SessionChecker: accounts, CallablePolicyReferences: accounts, DataURL: os.Getenv("ONTOLOGY_DATA_URL"), ExecutionURL: os.Getenv("ONTOLOGY_EXECUTION_URL"), ServiceToken: service, Help: help, SchemaAI: schemaAI})
	mux := http.NewServeMux()
	mux.Handle("/metadata/auth/", accounts.NewHandler())
	mux.Handle("/metadata/admin/", accounts.NewHandler())
	mux.Handle("/oauth/", accounts.NewHandler())
	mux.Handle("/.well-known/oauth-authorization-server", accounts.NewHandler())
	mux.Handle("POST /internal/identity/session", internalSession(service, accounts))
	mux.Handle("POST /internal/identity/mention-targets", internalMentionTargets(service, accounts))
	mux.Handle("POST /internal/identity/approval-candidates", internalApprovalCandidates(service, accounts))
	mux.Handle("POST /internal/metadata/query-directory", metadata.NewQueryDirectoryHandler(service, accounts, app))
	mux.Handle("POST /internal/authorization/decision", internalDecision(service, accounts))
	mux.Handle("/", app)
	addr := os.Getenv("ONTOLOGY_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:18080"
	}
	log.Printf("Metadata listening on %s", addr)
	protected, err := platform.TrustTLSProxy(platform.AuditRequests("metadata", platform.ProtectSessionRoutes(service, true, accounts, mux)), os.Getenv("ONTOLOGY_TRUSTED_PROXY_CIDRS"))
	if err != nil {
		return err
	}
	return platform.Serve(ctx, addr, protected)
}
