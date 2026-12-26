package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	data "github.com/wuhy80/AgentForge-Ontology/services/data"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func run() error {
	migrate := flag.Bool("migrate", false, "显式应用 Data 平台迁移后退出")
	initializeMapped := flag.Bool("initialize-mapped-writes", false, "显式初始化指定 MySQL 或 PostgreSQL 单表模型的写入设施后退出")
	mappedTenant := flag.String("tenant", "", "显式来源写初始化的租户ID")
	mappedSchema := flag.String("schema", "", "显式来源写初始化的Schema ID")
	flag.Parse()
	if *migrate && *initializeMapped {
		return fmt.Errorf("平台迁移与来源写初始化须分别显式执行")
	}
	if *initializeMapped && (*mappedTenant == "" || *mappedSchema == "") || !*initializeMapped && (*mappedTenant != "" || *mappedSchema != "") {
		return fmt.Errorf("来源写初始化须同时指定 -initialize-mapped-writes、-tenant 和 -schema")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	driver := os.Getenv("ONTOLOGY_DATA_DB_DRIVER")
	if driver != "" && driver != "mysql" && driver != "postgresql" {
		return fmt.Errorf("不支持的 Data 存储驱动")
	}
	start, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var e *storage.Engine
	var err error
	if driver == "postgresql" {
		dsn := os.Getenv("ONTOLOGY_DATA_POSTGRES_DSN")
		if *migrate {
			return migratePostgreSQL(ctx, dsn)
		}
		e, err = openPostgreSQL(start, dsn, 10, 5)
	} else {
		e, err = storage.Open(start, storage.Config{Driver: "mysql", DSN: os.Getenv("ONTOLOGY_MYSQL_DSN"), MaxOpen: 10, MaxIdle: 5})
	}
	if err != nil {
		return fmt.Errorf("Data 存储连接失败: %w", err)
	}
	defer e.Close()
	if *migrate {
		return storage.Migrate(ctx, e.DB(), "data", data.Migrations)
	}
	// Fail before listening or starting any worker. Never apply migrations here.
	if driver == "postgresql" && data.CheckPostgreSQLReady(start, e.DB()) != nil {
		return fmt.Errorf("Data PostgreSQL 存储未就绪，请检查显式迁移")
	}
	service, cursor := os.Getenv("ONTOLOGY_SERVICE_TOKEN"), os.Getenv("ONTOLOGY_CURSOR_SECRET")
	if len(service) < 32 || len(cursor) < 32 || service == cursor {
		return fmt.Errorf("服务和游标密钥须分别配置，至少32字节且不能相同")
	}
	if os.Getenv("ONTOLOGY_METADATA_URL") == "" {
		return fmt.Errorf("须配置 ONTOLOGY_METADATA_URL")
	}
	metadataURL := os.Getenv("ONTOLOGY_METADATA_URL")
	sourceKey := os.Getenv("ONTOLOGY_DATA_SOURCE_KEY")
	if sourceKey != "" && (len(sourceKey) < 32 || sourceKey == service || sourceKey == cursor) {
		return fmt.Errorf("数据源加密密钥至少32字节，且必须独立于服务及游标密钥")
	}
	checker := &platform.RemoteSessionChecker{URL: metadataURL, ServiceToken: service}
	sourceNetwork, err := data.NewSourceNetworkPolicy(os.Getenv("ONTOLOGY_SOURCE_NETWORK_RULES"), os.Getenv("ONTOLOGY_SOURCE_CA_FILES"))
	if err != nil {
		return err
	}
	config := data.Config{Engine: e, Authorizer: &platform.RemoteAuthorizer{URL: metadataURL, ServiceToken: service}, SessionChecker: checker, MetadataURL: metadataURL, ServiceToken: service, CursorSecret: cursor, DataSourceKey: sourceKey, SourceNetworkPolicy: sourceNetwork}
	config.SQLiteSources, err = data.ParseSQLiteSources(os.Getenv("ONTOLOGY_SQLITE_SOURCES"))
	if err != nil {
		return err
	}
	if *initializeMapped {
		initializeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if err := data.InitializeMappedWrites(initializeCtx, config, *mappedTenant, *mappedSchema); err != nil {
			return fmt.Errorf("来源写入初始化失败（%s）", data.MappedWriteInitializationCode(err))
		}
		return nil
	}
	config.ExecutionURL = os.Getenv("ONTOLOGY_EXECUTION_URL")
	config.Semantic, err = data.SemanticConfigFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	if driver == "postgresql" && config.Semantic != nil {
		return fmt.Errorf("PostgreSQL 平台不支持语义检索或知识问答模型配置")
	}
	app := data.NewHandler(config)
	addr := os.Getenv("ONTOLOGY_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:18081"
	}
	log.Printf("Data listening on %s", addr)
	session := platform.ProtectSessionRoutes(service, false, checker, app)
	var business http.Handler
	if os.Getenv("ONTOLOGY_DATA_CREATE_TIMINGS") == "1" {
		business = data.ProtectResourcesWithCreateTimings(session, log.New(os.Stderr, "", 0))
	} else {
		business = data.ProtectResources(session)
	}
	protected, err := platform.TrustTLSProxy(platform.AuditRequests("data", business), os.Getenv("ONTOLOGY_TRUSTED_PROXY_CIDRS"))
	if err != nil {
		return err
	}
	workerCtx, stopWorker := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Go(func() { data.RunSavedSnapshotWorker(workerCtx, config) })
	workers.Go(func() { data.RunLifecycleNoticeWorker(workerCtx, config) })
	workers.Go(func() { data.RunLifecycleComputeWorker(workerCtx, config) })
	workers.Go(func() { data.RunCSVImportWorker(workerCtx, config) })
	workers.Go(func() { data.RunApprovalReminderWorker(workerCtx, config) })
	defer func() {
		stopWorker()
		workers.Wait()
	}()
	return platform.Serve(ctx, addr, protected)
}
