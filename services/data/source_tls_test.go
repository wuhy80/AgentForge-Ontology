package data

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"net"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestSourceCloudTrust(t *testing.T) {
	const rules = `[{"host":"cloud.example.org","ports":[5432]}]`
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	file := filepath.Join(t.TempDir(), "root.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	files, _ := json.Marshal(map[string]string{"cloud.example.org": file})
	p, err := NewSourceNetworkPolicy(rules, string(files))
	if err != nil {
		t.Fatal(err)
	}
	cfg := p.verifiedTLS(sourceTLSHost("Cloud.example.org."))
	if cfg.RootCAs == nil || cfg.ServerName != "cloud.example.org" || cfg.InsecureSkipVerify || p.verifiedTLS("other.example.org").RootCAs != nil {
		t.Fatal("incorrect TLS scope")
	}
	for _, raw := range []string{"null", "bad", `{"unknown.example.org":"secret"}`, `{"cloud.example.org":"secret"}`} {
		if _, err := NewSourceNetworkPolicy(rules, raw); err == nil {
			t.Fatal("accepted invalid CA configuration")
		}
	}
	requireSourceVersionCode(t, sourceVersionError(context.DeadlineExceeded), "source_connection_timeout")
	requireSourceVersionCode(t, sourceVersionError(&tls.CertificateVerificationError{}), "source_tls_failed")
}

// The disposable TLS fixture binds only to localhost. Simulate the dial at
// the network boundary while retaining the real driver, SNI and version check.
func TestSourceCloudPostgresTLS(t *testing.T) {
	port, err := strconv.Atoi(os.Getenv("SOURCE_TLS_TEST_PORT"))
	if err != nil {
		t.Skip("requires isolated PostgreSQL TLS fixture")
	}
	const host = "cloud.example.org"
	files, _ := json.Marshal(map[string]string{host: os.Getenv("SOURCE_TLS_TEST_CA")})
	p, err := NewSourceNetworkPolicy(`[{"host":"cloud.example.org","ports":[5432]}]`, string(files))
	if err != nil {
		t.Fatal(err)
	}
	p.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	p.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	}
	s := c.DataSource{Driver: "postgresql", Host: host, Port: 5432, Username: "postgres", Database: "postgres", TLSMode: "verify-full", VersionPolicy: "auto"}
	db, _, err := connectSource(context.Background(), s, os.Getenv("SOURCE_TLS_TEST_PASSWORD"), p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var encrypted bool
	if err := db.QueryRow("SELECT ssl FROM pg_stat_ssl WHERE pid=pg_backend_pid()").Scan(&encrypted); err != nil || !encrypted || db.Stats().MaxOpenConnections != 2 {
		t.Fatal("TLS connection or pool limit failed", err)
	}
	password := os.Getenv("SOURCE_TLS_TEST_PASSWORD")
	result := CheckCloudSource(context.Background(), c.DataSourceInput{
		Name: "预检", Driver: s.Driver, Host: host, Port: s.Port, Username: s.Username,
		Database: s.Database, Password: &password, TLSMode: s.TLSMode, ChannelBinding: "require",
	}, p)
	if result.Code != "ok" || !result.Compatible || !result.Create {
		t.Fatal("cloud preflight failed", result.Code)
	}
	p.roots = nil
	_, _, err = connectSource(context.Background(), s, "", p)
	requireSourceVersionCode(t, err, "source_tls_failed")
}

func TestCloudDirectEndpoint(t *testing.T) {
	in := c.DataSourceInput{Name: "test", Driver: "postgresql", Host: "ep-demo.eu.neon.tech", Database: "db", Username: "reader", ChannelBinding: "require"}
	old, err := sourceConfig(in)
	if err != nil || old.ChannelBinding != "require" {
		t.Fatal(err)
	}
	if selectableSource(old).ChannelBinding != "" {
		t.Fatal("admin option exposed")
	}
	next := old
	next.ChannelBinding = ""
	if err := inheritSourceBinding(old, &next); err != nil || next.ChannelBinding != "require" {
		t.Fatal("lost strict policy", err)
	}
	for _, tc := range []struct {
		host, driver, tls, mode string
		port                    int
	}{
		{"EP-test-pooler.us.neon.tech.", "postgresql", "verify-full", "", 5432},
		{"aws.pooler.supabase.com", "postgresql", "verify-full", "", 5432},
		{"db.project.supabase.co", "postgresql", "verify-full", "", 6543},
		{"project.supabase.co", "postgresql", "verify-full", "", 5432},
		{"db.project.supabase.co", "mysql", "verify-full", "", 5432},
		{"demo.aivencloud.com", "mysql", "disable", "", 3306},
		{"server.tidbcloud.com", "mysql", "verify-full", "", 4000},
		{"db.example", "mysql", "verify-full", "require", 3306},
		{"db.example", "postgresql", "require", "require", 5432},
	} {
		in.Host, in.Driver, in.TLSMode, in.ChannelBinding, in.Port = tc.host, tc.driver, tc.tls, tc.mode, tc.port
		if _, err := sourceConfig(in); err == nil {
			t.Fatal("accepted", tc)
		}
	}
}
