package main

import (
	"context"
	"database/sql"
	"errors"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
)

func openPostgreSQL(ctx context.Context, dsn string, maxOpen, maxIdle int) (*storage.Engine, error) {
	if dsn == "" {
		return nil, errors.New("须配置 ONTOLOGY_DATA_POSTGRES_DSN")
	}
	registry := storage.NewRegistry()
	if err := postgresql.RegisterDynamicSchema(registry); err != nil {
		return nil, err
	}
	engine, err := registry.Open(ctx, storage.Config{Driver: "postgresql", DSN: dsn, MaxOpen: maxOpen, MaxIdle: maxIdle})
	if err != nil {
		return nil, errors.New("Data PostgreSQL 存储连接失败")
	}
	return engine, nil
}

func migratePostgreSQL(ctx context.Context, dsn string) error {
	engine, err := openPostgreSQL(ctx, dsn, 2, 1)
	if err != nil {
		return err
	}
	defer engine.Close()
	if err := postgresql.MigrateWithSetup(ctx, engine, "data", data.PostgreSQLMigrations, func(tx *sql.Tx, _ map[string]bool) error {
		return data.CheckPostgreSQLMigration(ctx, tx)
	}); err != nil {
		if errors.Is(err, storage.ErrMigrationChanged) || errors.Is(err, storage.ErrMigrationNeedsRepair) {
			return errors.New("Data PostgreSQL 迁移记录异常，请检查已有迁移")
		}
		return errors.New("Data PostgreSQL 显式迁移失败")
	}
	return nil
}
