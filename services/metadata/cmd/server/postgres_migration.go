package main

import (
	"context"
	"errors"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/internal/pgmigration"
)

func migratePostgreSQL(ctx context.Context, migrate, bootstrap bool, dsn string) error {
	if !migrate || bootstrap {
		return errors.New("Metadata PostgreSQL 当前仅支持显式迁移，尚未开放服务启动和管理员初始化")
	}
	if dsn == "" {
		return errors.New("须配置 ONTOLOGY_METADATA_POSTGRES_DSN")
	}
	registry := storage.NewRegistry()
	if err := postgresql.Register(registry); err != nil {
		return err
	}
	engine, err := registry.Open(ctx, storage.Config{Driver: "postgresql", DSN: dsn, MaxOpen: 2, MaxIdle: 1})
	if err != nil {
		return errors.New("Metadata PostgreSQL 存储连接失败")
	}
	defer engine.Close()
	return pgmigration.Migrate(ctx, engine)
}
