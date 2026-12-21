package main

import "testing"

func TestExecutionDatabaseSelection(t *testing.T) {
	for _, tc := range []struct{ driver, mysql, pg, wantDriver, wantDSN string }{
		{"", "default", "ignored", "mysql", "default"},
		{"mysql", "first", "ignored", "mysql", "first"},
		{"postgresql", "ignored", "selected", "postgresql", "selected"},
		{"postgresql", "fallback", "", "", ""},
		{"mysql", "", "fallback", "", ""},
		{"postgres", "unused", "unused", "", ""},
	} {
		env := map[string]string{"ONTOLOGY_EXECUTION_DB_DRIVER": tc.driver, "ONTOLOGY_MYSQL_DSN": tc.mysql, "ONTOLOGY_EXECUTION_POSTGRES_DSN": tc.pg}
		cfg, err := databaseConfig(func(key string) string { return env[key] })
		if (err == nil) != (tc.wantDriver != "") || cfg.Driver != tc.wantDriver || cfg.DSN != tc.wantDSN {
			t.Fatalf("incorrect execution database selection for %q", tc.driver)
		}
	}
}
