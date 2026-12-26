package data

import (
	"context"
	"encoding/json"
	mysql "github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"testing"
)

func testSourceNetworkPolicy(t *testing.T) *SourceNetworkPolicy {
	t.Helper()
	ports := []int{23306, 23307, 23308, 25432, 3306, 5432}
	// A fresh isolated MySQL fixture may use another loopback port. Keep this
	// test-only allowlist tied to the explicitly configured DSN, never all ports.
	for _, name := range []string{"MYSQL_TEST_DSN", "MYSQL_SOURCE_TEST_DSN", "MAPPED_WRITE_TEST_DSN", "MAPPED_SHARED_WRITE_TEST_DSN", "MYSQL_INCOMPATIBLE_NGRAM_TEST_DSN"} {
		if cfg, err := mysql.ParseDSN(os.Getenv(name)); err == nil && cfg.Net == "tcp" {
			if host, rawPort, err := net.SplitHostPort(cfg.Addr); err == nil && net.ParseIP(host).IsLoopback() {
				if port, err := strconv.Atoi(rawPort); err == nil && port > 0 && port <= 65535 && !slices.Contains(ports, port) {
					ports = append(ports, port)
				}
			}
		}
	}
	for _, name := range []string{"POSTGRES_SOURCE_TEST_DSN", "FULLTEXT_POSTGRES_TEST_DSN"} {
		if source, err := url.Parse(os.Getenv(name)); err == nil && net.ParseIP(source.Hostname()).IsLoopback() {
			if port, err := strconv.Atoi(source.Port()); err == nil && port > 0 && port <= 65535 && !slices.Contains(ports, port) {
				ports = append(ports, port)
			}
		}
	}
	raw, _ := json.Marshal([]sourceNetworkRule{{CIDR: "127.0.0.0/8", Ports: ports, AllowInsecureTLS: true}, {CIDR: "::1/128", Ports: ports, AllowInsecureTLS: true}})
	p, err := ParseSourceNetworkPolicy(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSourceNetworkDeniesUnlistedAddressesPortsAndInsecureTLS(t *testing.T) {
	for _, raw := range []string{`[]`, `null`, `[{"cidr":"0.0.0.0/0","ports":[3306]}]`, `[{"cidr":"127.0.0.1/32","ports":[0]}]`, `[{"cidr":"127.0.0.1/32","ports":[3306],"unknown":true}]`} {
		if _, err := ParseSourceNetworkPolicy(raw); err == nil {
			t.Fatalf("accepted invalid policy %s", raw)
		}
	}
	p, err := ParseSourceNetworkPolicy(`[{"cidr":"127.0.0.1/32","ports":[3306]}]`)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		host string
		port int
		tls  string
	}{{"127.0.0.1", 22, "verify-full"}, {"127.0.0.1", 3306, "disable"}, {"127.0.0.1", 3306, "require"}, {"10.0.0.1", 3306, "verify-full"}, {"169.254.169.254", 3306, "verify-full"}, {"::1", 3306, "verify-full"}} {
		if _, err := p.addresses(context.Background(), c.DataSource{Host: test.host, Port: test.port, TLSMode: test.tls}); err == nil {
			t.Fatalf("unlisted connection accepted: %+v", test)
		}
	}
	if _, err := (*SourceNetworkPolicy)(nil).addresses(context.Background(), c.DataSource{Host: "127.0.0.1", Port: 3306, TLSMode: "verify-full"}); err == nil {
		t.Fatal("missing policy allowed connection")
	}
}

func TestSourceNetworkPinsDNSAndChecksEveryDial(t *testing.T) {
	p, _ := ParseSourceNetworkPolicy(`[{"cidr":"203.0.113.10/32","ports":[3306]}]`)
	answers := []netip.Addr{netip.MustParseAddr("203.0.113.10")}
	p.lookup = func(context.Context, string) ([]netip.Addr, error) { return answers, nil }
	dials := 0
	p.dial = func(_ context.Context, network, address string) (net.Conn, error) {
		dials++
		if network != "tcp" || address != "203.0.113.10:3306" {
			t.Fatal("hostname or uninspected IP reached dial")
		}
		client, server := net.Pipe()
		server.Close()
		return client, nil
	}
	source := c.DataSource{Host: "db.example", Port: 3306, TLSMode: "verify-full"}
	conn, err := p.connect(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	answers = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	if _, err = p.connect(context.Background(), source); err == nil || dials != 1 {
		t.Fatal("DNS rebinding reached network")
	}
	answers = []netip.Addr{netip.MustParseAddr("203.0.113.10"), netip.MustParseAddr("127.0.0.1")}
	if _, err = p.connect(context.Background(), source); err == nil || dials != 1 {
		t.Fatal("mixed DNS answers reached network")
	}
}

func TestSourceNetworkExactHost(t *testing.T) {
	for _, raw := range []string{
		`[{"host":"*.example.com","ports":[5432]}]`,
		`[{"host":"localhost","ports":[5432]}]`,
		`[{"host":"127.0.0.1","ports":[5432]}]`,
		`[{"host":"db.example","ports":[5432],"allowInsecureTLS":true}]`,
		`[{"host":"db.example","cidr":"127.0.0.1/32","ports":[5432]}]`,
		`[{"host":"db.example","ports":[5432]},{"host":"DB.example","ports":[3306]}]`,
	} {
		if _, err := ParseSourceNetworkPolicy(raw); err == nil {
			t.Fatalf("accepted invalid policy %s", raw)
		}
	}
	p, err := ParseSourceNetworkPolicy(`[{"host":"DB.example","ports":[5432]}]`)
	if err != nil {
		t.Fatal(err)
	}
	answers := []netip.Addr{netip.MustParseAddr("8.8.8.8")}
	p.lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		if host != "db.example." {
			t.Fatalf("unexpected DNS lookup %q", host)
		}
		return answers, nil
	}
	var dials []string
	p.dial = func(_ context.Context, network, address string) (net.Conn, error) {
		dials = append(dials, address)
		client, server := net.Pipe()
		server.Close()
		return client, nil
	}
	ctx := context.Background()
	source := c.DataSource{Host: "Db.example", Port: 5432, TLSMode: "verify-full"}
	for _, host := range []string{"other.db.example", "db.example.net", "8.8.8.8"} {
		other := source
		other.Host = host
		if _, err := p.connect(ctx, other); err == nil {
			t.Fatalf("accepted %s", host)
		}
	}
	for _, ip := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		answers[0] = netip.MustParseAddr(ip)
		conn, err := p.connect(ctx, source)
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}
	// Existing CIDR rules may authorize local addresses but must not relax
	// TLS, ports or public address checks on a configured hostname.
	p.entries = testSourceNetworkPolicy(t).entries
	for _, bad := range []c.DataSource{
		{Host: "db.example.", Port: 5432, TLSMode: "require"},
		{Host: "db.example", Port: 3306, TLSMode: "verify-full"},
		{Host: "db.example", Port: 5432, TLSMode: "disable"},
	} {
		if _, err := p.connect(ctx, bad); err == nil {
			t.Fatal("accepted wrong port or TLS mode")
		}
	}
	for _, ip := range []string{"127.0.0.1", "::1", "::ffff:10.0.0.1", "100.64.1.1", "169.254.169.254", "198.18.0.1", "192.0.2.1", "fc00::1", "64:ff9b::a00:1", "2002::1", "2001:db8::1", "::", "224.0.0.1", "240.0.0.1"} {
		answers = []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr(ip)}
		if _, err := p.connect(ctx, source); err == nil {
			t.Fatalf("accepted mixed answer %s", ip)
		}
	}
	if !slices.Equal(dials, []string{"8.8.8.8:5432", "[2606:4700:4700::1111]:5432"}) {
		t.Fatalf("unexpected dials: %v", dials)
	}
}
