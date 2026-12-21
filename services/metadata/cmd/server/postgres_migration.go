package main

import (
	"context"
	"errors"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
)

func openPostgreSQL(ctx context.Context, dsn string) (*storage.Engine, error) {
	if dsn == "" {
		return nil, errors.New("未配置 Metadata PostgreSQL 连接地址")
	}
	registry := storage.NewRegistry()
	if err := postgresql.Register(registry); err != nil {
		return nil, err
	}
	engine, err := registry.Open(ctx, storage.Config{Driver: "postgresql", DSN: dsn, MaxOpen: 10, MaxIdle: 5})
	if err != nil {
		return nil, errors.New("无法连接 Metadata PostgreSQL")
	}
	return engine, nil
}
