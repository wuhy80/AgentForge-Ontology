package data

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	mysql "github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type sourceNetworkRule struct {
	CIDR             string `json:"cidr,omitempty"`
	Host             string `json:"host,omitempty"`
	Ports            []int  `json:"ports"`
	AllowInsecureTLS bool   `json:"allowInsecureTLS"`
}
type sourceNetworkEntry struct {
	prefix   netip.Prefix
	ports    map[int]bool
	insecure bool
}

// SourceNetworkPolicy is operator-owned. Tenant input cannot expand it.
// An absent policy denies all external source connections.
type SourceNetworkPolicy struct {
	roots   sourceRootPools
	entries []sourceNetworkEntry
	hosts   map[string]map[int]bool
	lookup  func(context.Context, string) ([]netip.Addr, error)
	dial    func(context.Context, string, string) (net.Conn, error)
}

var sourceDNSName = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

func ParseSourceNetworkPolicy(raw string) (*SourceNetworkPolicy, error) {
	p := &SourceNetworkPolicy{hosts: make(map[string]map[int]bool), lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}, dial: (&net.Dialer{Timeout: 5 * time.Second}).DialContext}
	if raw == "" {
		return p, nil
	}
	if len(raw) > 32768 {
		return nil, fmt.Errorf("数据源网络规则超过长度限制")
	}
	var rules []sourceNetworkRule
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&rules) != nil || decoder.Decode(new(any)) != io.EOF || len(rules) == 0 || len(rules) > 64 {
		return nil, fmt.Errorf("数据源网络规则须为1至64项JSON数组")
	}
	for _, rule := range rules {
		if len(rule.Ports) == 0 || len(rule.Ports) > 32 {
			return nil, fmt.Errorf("数据源网络规则须指定1至32个端口")
		}
		ports := map[int]bool{}
		for _, port := range rule.Ports {
			if port < 1 || port > 65535 || ports[port] {
				return nil, fmt.Errorf("数据源允许端口无效或重复")
			}
			ports[port] = true
		}
		if rule.Host != "" {
			host := strings.ToLower(rule.Host)
			if rule.CIDR != "" || rule.AllowInsecureTLS || len(host) > 253 || !sourceDNSName.MatchString(host) || p.hosts[host] != nil {
				return nil, fmt.Errorf("域名规则须指定唯一完整域名，禁止同时指定CIDR或放宽TLS")
			}
			p.hosts[host] = ports
			continue
		}
		prefix, err := netip.ParsePrefix(rule.CIDR)
		if err != nil || prefix.Bits() == 0 || prefix.Addr().Is4In6() {
			return nil, fmt.Errorf("数据源网络规则须指定明确CIDR或完整域名")
		}
		p.entries = append(p.entries, sourceNetworkEntry{prefix.Masked(), ports, rule.AllowInsecureTLS})
	}
	return p, nil
}

func sourceNetworkDenied() error {
	return problem(403, "source_network_denied", "数据源地址、端口或TLS模式未获部署方允许，请联系平台管理员")
}

func (p *SourceNetworkPolicy) allowed(address netip.Addr, source c.DataSource) bool {
	address = address.Unmap()
	if !address.IsValid() || address.Zone() != "" || address.IsUnspecified() || address.IsMulticast() || address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() {
		return false
	}
	if p == nil {
		return false
	}
	for _, entry := range p.entries {
		if entry.prefix.Contains(address) && entry.ports[source.Port] && (source.TLSMode == "verify-full" || entry.insecure) {
			return true
		}
	}
	return false
}

// IsGlobalUnicast includes private and special-purpose ranges. DNS rules
// intentionally exclude these, including IPv6 transition and translation space.
var sourceV6Global = netip.MustParsePrefix("2000::/3")
var sourceSpecialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func publicSourceAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.Zone() != "" || (addr.Is6() && !sourceV6Global.Contains(addr)) {
		return false
	}
	for _, prefix := range sourceSpecialNetworks {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func (p *SourceNetworkPolicy) addresses(ctx context.Context, source c.DataSource) ([]netip.Addr, error) {
	if p == nil {
		return nil, sourceNetworkDenied()
	}
	// A named endpoint must never inherit weaker permissions from a CIDR.
	host := strings.ToLower(strings.TrimSuffix(source.Host, "."))
	ports, named := p.hosts[host]
	if named {
		if !ports[source.Port] || source.TLSMode != "verify-full" {
			return nil, sourceNetworkDenied()
		}
		source.Host = host + "." // absolute lookup, bypass DNS search suffixes
	} else if len(p.entries) == 0 {
		return nil, sourceNetworkDenied()
	}
	addresses := []netip.Addr{}
	if address, err := netip.ParseAddr(source.Host); err == nil {
		addresses = append(addresses, address)
	} else {
		var err error
		addresses, err = p.lookup(ctx, source.Host)
		if err != nil {
			return nil, sourceNetworkDenied()
		}
	}
	if len(addresses) == 0 || len(addresses) > 16 {
		return nil, sourceNetworkDenied()
	}
	// Mixed allowed/denied DNS answers are rejected, including rebinding.
	for _, address := range addresses {
		if (named && !publicSourceAddress(address)) || (!named && !p.allowed(address, source)) {
			return nil, sourceNetworkDenied()
		}
	}
	return addresses, nil
}

func (p *SourceNetworkPolicy) connect(ctx context.Context, source c.DataSource) (net.Conn, error) {
	addresses, err := p.addresses(ctx, source)
	if err != nil {
		return nil, err
	}
	for _, address := range addresses {
		// Dial the inspected numeric address, never resolve the hostname again.
		conn, err := p.dial(ctx, "tcp", net.JoinHostPort(address.Unmap().String(), strconv.Itoa(source.Port)))
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, problem(422, "source_connection_failed", "无法连接数据源，请核对地址、凭据、TLS和数据库权限")
}

type sourceDialKey struct{}
type sourceDialScope struct {
	policy *SourceNetworkPolicy
	source c.DataSource
}
type sourcePolicyConnector struct {
	driver.Connector
	scope sourceDialScope
}

func (p sourcePolicyConnector) Connect(ctx context.Context) (driver.Conn, error) {
	return p.Connector.Connect(context.WithValue(ctx, sourceDialKey{}, p.scope))
}

func init() {
	mysql.RegisterDialContext("ontology-source", func(ctx context.Context, _ string) (net.Conn, error) {
		scope, ok := ctx.Value(sourceDialKey{}).(sourceDialScope)
		if !ok {
			return nil, sourceNetworkDenied()
		}
		return scope.policy.connect(ctx, scope.source)
	})
}
