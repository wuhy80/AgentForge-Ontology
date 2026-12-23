package data

import (
	"os"
	"testing"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
)

func savedPlatformTestEngine(t *testing.T, driver string) *storage.Engine {
	t.Helper()
	return isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_SAVED_TEST_DSN")
}

func sourceRegistryTestEngine(t *testing.T, driver string) *storage.Engine {
	t.Helper()
	return isolatedPlatformTestEngine(t, driver, "DATA_POSTGRES_SOURCE_REGISTRY_TEST_DSN")
}

func isolatedPlatformTestEngine(t *testing.T, driver, postgresDSNKey string) *storage.Engine {
	t.Helper()
	registry := storage.NewRegistry()
	key := "MYSQL_TEST_DSN"
	if driver == "postgresql" {
		if err := postgresql.RegisterDynamicSchema(registry); err != nil {
			t.Fatal(err)
		}
		key = postgresDSNKey
	}
	dsn := os.Getenv(key)
	if dsn == "" {
		t.Skip("set " + key + " for an isolated Data platform database")
	}
	engine, err := registry.Open(t.Context(), storage.Config{Driver: driver, DSN: dsn, MaxOpen: 8, MaxIdle: 2})
	if err != nil {
		t.Fatal("cannot open isolated Data platform test store")
	}
	t.Cleanup(func() { engine.Close() })
	if driver == "mysql" {
		if err = storage.Migrate(t.Context(), engine.DB(), "data", Migrations); err != nil {
			t.Fatal("Data platform migration failed")
		}
	}
	return engine
}
