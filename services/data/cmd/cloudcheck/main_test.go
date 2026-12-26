package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/wuhy80/AgentForge-Ontology/services/data"
)

func TestPreflightRedaction(t *testing.T) {
	for _, tc := range []struct{ key, value, want string }{
		{"", "", "source_network_denied"},
		{"ONTOLOGY_SOURCE_NETWORK_RULES", "private-rule", "ONTOLOGY_SOURCE_NETWORK_RULES"},
		{"ONTOLOGY_CLOUD_PORT", "private-port", "ONTOLOGY_CLOUD_PORT"},
		{"ONTOLOGY_CLOUD_HOST", "ep-test-pooler.example.neon.tech", "cloud_pooler_unsupported"},
		{"ONTOLOGY_CLOUD_HOST", "project.supabase.co", "cloud_direct_required"},
		{"ONTOLOGY_CLOUD_HOST", "gateway.tidbcloud.com", "cloud_product_unsupported"},
		{"ONTOLOGY_CLOUD_CHANNEL_BINDING", "private-mode", "cloud_channel_binding_invalid"},
		{"ONTOLOGY_CLOUD_DRIVER", "private-driver", "invalid_source"},
		{"ONTOLOGY_CLOUD_PASSWORD", "", "invalid_source"},
	} {
		env := map[string]string{
			"ONTOLOGY_CLOUD_DRIVER": "postgresql", "ONTOLOGY_CLOUD_HOST": "private.example.com",
			"ONTOLOGY_CLOUD_DATABASE": "private-db", "ONTOLOGY_CLOUD_USERNAME": "private-user",
			"ONTOLOGY_CLOUD_PASSWORD": "private-password",
		}
		env[tc.key] = tc.value
		var out bytes.Buffer
		if run(func(k string) string { return env[k] }, &out) || !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "private") {
			t.Fatalf("unexpected report %q", out.String())
		}
	}
}

func TestGrantScope(t *testing.T) {
	for driver, scope := range map[string]string{"mysql": "库级", "postgresql": "public"} {
		var out bytes.Buffer
		if !report(&out, data.CloudCheck{Driver: driver, Code: "ok", Connected: true, Compatible: true, Select: true}) ||
			!strings.Contains(out.String(), scope) || !strings.Contains(out.String(), "SELECT true  INSERT false") {
			t.Fatal(out.String())
		}
		out.Reset()
		if report(&out, data.CloudCheck{Driver: driver, Code: "source_grants_unavailable", Connected: true, Compatible: true}) ||
			strings.Contains(out.String(), "INSERT") {
			t.Fatal(out.String())
		}
	}
}
