package integration_test

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
)

var graphDatabaseName = regexp.MustCompile(`^security_graph_[A-Za-z0-9_]+$`)

// Validate the whole set before opening even the first connection. Never
// include a raw DSN or a driver error in the diagnostic.
func graphDatabaseNames(dsns [4]string) ([4]string, error) {
	var names [4]string
	seen := map[string]bool{}
	for i, dsn := range dsns {
		cfg, err := mysql.ParseDSN(dsn)
		if err != nil || cfg.Net != "tcp" || len(cfg.DBName) > 64 || !graphDatabaseName.MatchString(cfg.DBName) ||
			cfg.MultiStatements || cfg.InterpolateParams || cfg.AllowAllFiles {
			return names, fmt.Errorf("graph DSN %d requires a dedicated security_graph_ MySQL database", i+1)
		}
		addr, err := netip.ParseAddrPort(cfg.Addr)
		if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 {
			return names, fmt.Errorf("graph DSN %d requires a loopback IP and TCP port", i+1)
		}
		// The MySQL driver executes unrecognized DSN options as SET expressions.
		for key, value := range cfg.Params {
			if key != "charset" || value != "utf8mb4" {
				return names, fmt.Errorf("unsupported MySQL session option in graph DSN %d", i+1)
			}
		}
		key := strings.ToLower(cfg.DBName)
		if seen[key] {
			return names, fmt.Errorf("graph migration requires four distinct database names")
		}
		seen[key] = true
		names[i] = cfg.DBName
	}
	return names, nil
}

func TestOntologyGraphDatabaseGuard(t *testing.T) {
	const local = "tester@tcp(127.0.0.1:3306)/"
	dsns := [4]string{local + "security_graph_src_meta?charset=utf8mb4&parseTime=true&loc=UTC",
		local + "security_graph_src_data", local + "security_graph_dst_meta", local + "security_graph_dst_data"}
	if names, err := graphDatabaseNames(dsns); err != nil || names[0] != "security_graph_src_meta" {
		t.Fatal("rejected dedicated loopback databases")
	}
	for _, invalid := range []string{
		"", local + "ontology_data", local + "security_graph_", local + "security_graph_test.bad",
		"tester@tcp(192.0.2.1:3306)/security_graph_remote", "tester@unix(/tmp/mysql.sock)/security_graph_other",
		local + "security_graph_bad?multiStatements=true", local + "security_graph_bad?session_option=x",
	} {
		for i := range dsns {
			bad := dsns
			bad[i] = invalid
			if _, err := graphDatabaseNames(bad); err == nil {
				t.Fatalf("accepted unsafe graph DSN at index %d", i)
			}
		}
	}
	dsns[3] = "tester@tcp([::1]:3307)/security_graph_SRC_META"
	if _, err := graphDatabaseNames(dsns); err == nil {
		t.Fatal("accepted duplicate graph database names")
	}
}
