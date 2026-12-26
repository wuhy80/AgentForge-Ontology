package data

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"os"
	"strings"
)

type sourceRootPools map[string]*x509.CertPool

func sourceTLSHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// NewSourceNetworkPolicy reads deployment-owned trust anchors once at startup.
// A custom CA replaces system roots only for the corresponding named endpoint.
func NewSourceNetworkPolicy(rules, caFiles string) (*SourceNetworkPolicy, error) {
	p, err := ParseSourceNetworkPolicy(rules)
	if err != nil || caFiles == "" {
		return p, err
	}
	var files map[string]string
	invalid := errors.New("数据源 CA 配置须为已允许的小写域名到有效 PEM 证书文件的映射")
	if len(caFiles) > 32768 || json.Unmarshal([]byte(caFiles), &files) != nil || files == nil {
		return nil, invalid
	}
	p.roots = make(sourceRootPools)
	for host, path := range files {
		if p.hosts[host] == nil {
			return nil, invalid
		}
		pem, err := os.ReadFile(path)
		pool := x509.NewCertPool()
		if err != nil || !pool.AppendCertsFromPEM(pem) {
			return nil, invalid
		}
		p.roots[host] = pool
	}
	return p, nil
}

func (p *SourceNetworkPolicy) verifiedTLS(host string) *tls.Config {
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if p != nil {
		cfg.RootCAs = p.roots[host]
	}
	return cfg
}
