package main

import (
	"context"
	"errors"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
)

// PostgreSQL platform DDL is separate from mapped-source initialization.
// Keep the MySQL-only runtime unreachable until its repositories are ported.
func migratePostgreSQL(ctx context.Context, migrate bool, dsn string) error {
	if !migrate {
		return errors.New("Data PostgreSQL 当前仅支持显式迁移")
	}
	if dsn == "" {
		return errors.New("须配置 ONTOLOGY_DATA_POSTGRES_DSN")
	}
	registry := storage.NewRegistry()
	if err := postgresql.RegisterDynamicSchema(registry); err != nil {
		return err
	}
	engine, err := registry.Open(ctx, storage.Config{Driver: "postgresql", DSN: dsn, MaxOpen: 2, MaxIdle: 1})
	if err != nil {
		return errors.New("Data PostgreSQL 存储连接失败")
	}
	defer engine.Close()
	if err := postgresql.Migrate(ctx, engine, "data", data.PostgreSQLMigrations); err != nil {
		if errors.Is(err, storage.ErrMigrationChanged) || errors.Is(err, storage.ErrMigrationNeedsRepair) {
			return errors.New("Data PostgreSQL 迁移记录异常，请检查已有迁移")
		}
		return errors.New("Data PostgreSQL 显式迁移失败")
	}
	return nil
}
