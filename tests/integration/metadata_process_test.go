package integration_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

// The launcher provisions and migrates both disposable databases. Validate
// both targets before even the first bootstrap can create an account.
func TestMetadataServerProcess(t *testing.T) {
	binary := os.Getenv("ONTOLOGY_TEST_METADATA_BINARY")
	if binary == "" {
		t.Skip("set ONTOLOGY_TEST_METADATA_BINARY to run the isolated Metadata process tests")
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal("invalid Metadata binary path")
	}
	opa, err := url.Parse(os.Getenv("ONTOLOGY_TEST_OPA_URL"))
	if err != nil || opa.Scheme != "http" || !metadataProcessAddress(opa.Host) ||
		opa.User != nil || (opa.Path != "" && opa.Path != "/") || opa.RawQuery != "" || opa.Fragment != "" {
		t.Fatal("expected a local OPA test endpoint")
	}
	targets := []struct{ name, driver, key, value string }{
		{"MySQL", "mysql", "ONTOLOGY_MYSQL_DSN", os.Getenv("ONTOLOGY_TEST_METADATA_DSN")},
		{"PostgreSQL", "postgresql", "ONTOLOGY_METADATA_POSTGRES_DSN", os.Getenv("ONTOLOGY_TEST_METADATA_POSTGRES_DSN")},
	}
	for _, target := range targets {
		if !metadataProcessDatabase(target.driver, target.value) {
			t.Fatalf("refusing unverified %s process database", target.name)
		}
	}
	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			data := httptest.NewServer(http.NotFoundHandler())
			t.Cleanup(data.Close)
			if !metadataProcessAddress(data.Listener.Addr().String()) {
				t.Fatal("Data stub must use IPv4 loopback")
			}
			// Set Env explicitly on every command. Only bootstrap gets the
			// administrator credentials, and child output stays disconnected.
			env := []string{
				"ONTOLOGY_METADATA_DB_DRIVER=" + target.driver,
				target.key + "=" + target.value,
				"ONTOLOGY_OPA_URL=http://" + opa.Host,
				"ONTOLOGY_DATA_URL=" + data.URL,
				"ONTOLOGY_SERVICE_TOKEN=" + rand.Text() + rand.Text(),
			}
			login := c.LoginRequest{Tenant: "process-" + c.NewID(), Username: "admin-" + c.NewID(), Password: rand.Text()}
			address := metadataProcessPort(t)
			env = append(env, "ONTOLOGY_LISTEN="+address, "ONTOLOGY_PUBLIC_ORIGIN=http://"+address)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			bootstrap := exec.CommandContext(ctx, binary, "-bootstrap-admin")
			bootstrap.Env = append(env, "ONTOLOGY_BOOTSTRAP_TENANT="+login.Tenant,
				"ONTOLOGY_BOOTSTRAP_USERNAME="+login.Username, "ONTOLOGY_BOOTSTRAP_PASSWORD="+login.Password)
			if bootstrap.Run() != nil {
				t.Fatal("Metadata administrator bootstrap failed")
			}

			client := &http.Client{
				Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
				Timeout:       5 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			browser := metadataProcessBrowser{t: t, client: client, origin: "http://" + address}
			stop := browser.start(binary, env)
			admin := browser.login(login)
			csrf := browser.csrf
			browser.csrf = ""
			browser.call("POST", "/metadata/categories", c.Organization{Name: "不应创建"}, 403, nil)
			browser.csrf = csrf
			var category, group c.Organization
			browser.call("POST", "/metadata/categories", c.Organization{Name: "进程验证"}, 201, &category)
			browser.call("POST", "/metadata/groups", c.Organization{CategoryID: category.ID, Name: "基础模型"}, 201, &group)
			if category.ID == "" || category.TenantID != login.Tenant || category.Name != "进程验证" ||
				group.ID == "" || group.TenantID != login.Tenant || group.CategoryID != category.ID || group.Name != "基础模型" {
				t.Fatal("invalid organization ownership or names")
			}
			input := c.Definition{CategoryID: category.ID, GroupID: group.ID, Kind: c.KindSchema, Name: "项目",
				Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
					Properties: []c.Property{{Name: "项目名称", DataType: "string", Required: true}}}}
			var draft c.CurrentDefinition
			browser.call("POST", "/metadata/definitions", input, 201, &draft)
			d := draft.Definition
			if draft.Status != "draft" || draft.ETag == "" || d.ID == "" || d.TenantID != login.Tenant ||
				d.CategoryID != category.ID || d.GroupID != group.ID || d.Kind != input.Kind || d.Name != input.Name ||
				d.Schema == nil || len(d.Schema.Properties) != 1 || d.Schema.Properties[0].ID == "" ||
				d.Schema.Properties[0].Name != input.Schema.Properties[0].Name {
				t.Fatal("invalid created Schema draft")
			}
			browser.verify(category, group, draft)
			browser.logout()
			stop()

			stop = browser.start(binary, env)
			if browser.login(login) != admin {
				t.Fatal("administrator identity changed after restart")
			}
			browser.verify(category, group, draft)
			browser.logout()
			stop()
		})
	}
}

func metadataProcessAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	n, parseErr := strconv.ParseUint(port, 10, 16)
	return err == nil && host == "127.0.0.1" && parseErr == nil && n > 0
}

func metadataProcessDatabase(driver, value string) bool {
	const database = "security_process"
	switch driver {
	case "mysql":
		cfg, err := mysql.ParseDSN(value)
		if err != nil || cfg.Net != "tcp" || cfg.DBName != database || !metadataProcessAddress(cfg.Addr) {
			return false
		}
		// Require an explicit TCP address, never a default from the driver.
		return strings.HasSuffix(value, "@tcp("+cfg.Addr+")/"+database+"?parseTime=true")
	case "postgresql":
		u, err := url.Parse(value)
		// Match the launcher's URI and exclude alternate hosts, service
		// files, database overrides and other connection parameters.
		return err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") &&
			metadataProcessAddress(u.Host) && u.Path == "/"+database && u.RawPath == "" &&
			u.RawQuery == "sslmode=disable" && u.Fragment == ""
	}
	return false
}

func metadataProcessPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal("allocate Metadata loopback port")
	}
	address := l.Addr().String()
	if l.Close() != nil {
		t.Fatal("release Metadata loopback port")
	}
	return address
}

type metadataProcessBrowser struct {
	t      *testing.T
	client *http.Client
	origin string
	cookie *http.Cookie
	csrf   string
}

// Cancel only this command and wait for its process handle to be reaped
// before reusing the port. Cleanup also runs on failed HTTP assertions.
func (b *metadataProcessBrowser) start(binary string, env []string) func() {
	t := b.t
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, binary)
	cmd.Env = env
	if cmd.Start() != nil {
		cancel()
		t.Fatal("start Metadata server")
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		<-done
	})
	t.Cleanup(stop)
	ready, finish := context.WithTimeout(ctx, 20*time.Second)
	defer finish()
	for {
		req, err := http.NewRequestWithContext(ready, "GET", b.origin+"/readyz", nil)
		if err != nil {
			t.Fatal("build Metadata readiness request")
		}
		resp, err := b.client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return stop
			}
		}
		select {
		case <-done:
			t.Fatal("Metadata server exited before readiness")
		case <-ready.Done():
			t.Fatal("Metadata server readiness timed out")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (b *metadataProcessBrowser) call(method, path string, input any, want int, out any) []*http.Cookie {
	t := b.t
	t.Helper()
	var body bytes.Buffer
	if input != nil && json.NewEncoder(&body).Encode(input) != nil {
		t.Fatal("encode Metadata request")
	}
	req, err := http.NewRequestWithContext(t.Context(), method, b.origin+path, &body)
	if err != nil {
		t.Fatal("build Metadata request")
	}
	req.Header.Set("Origin", b.origin)
	req.Header.Set("Content-Type", "application/json")
	if b.cookie != nil {
		req.AddCookie(b.cookie)
		if method != http.MethodGet {
			req.Header.Set("X-CSRF-Token", b.csrf)
		}
	}
	resp, err := b.client.Do(req)
	if err != nil {
		t.Fatal("Metadata request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("unexpected Metadata HTTP status %d, want %d", resp.StatusCode, want)
	}
	if out != nil && json.NewDecoder(resp.Body).Decode(out) != nil {
		t.Fatal("decode Metadata result")
	}
	return resp.Cookies()
}

func (b *metadataProcessBrowser) login(input c.LoginRequest) string {
	b.t.Helper()
	var session c.Session
	cookies := b.call("POST", "/metadata/auth/login", input, 200, &session)
	if len(cookies) != 1 || cookies[0].Name != identity.SessionCookieName || !cookies[0].HttpOnly ||
		cookies[0].Value == "" || session.CSRFToken == "" || !session.User.Administrator ||
		session.User.ID == "" || session.User.TenantID != input.Tenant || session.User.Username != input.Username {
		b.t.Fatal("invalid Metadata administrator session")
	}
	b.cookie, b.csrf = cookies[0], session.CSRFToken
	var current c.Session
	b.call("GET", "/metadata/auth/session", nil, 200, &current)
	if current.User.ID != session.User.ID || current.User.TenantID != input.Tenant || current.CSRFToken != b.csrf {
		b.t.Fatal("Metadata session verification failed")
	}
	return current.User.ID
}

func (b *metadataProcessBrowser) verify(category, group c.Organization, draft c.CurrentDefinition) {
	b.t.Helper()
	var categories, groups struct{ Data []c.Organization }
	b.call("GET", "/metadata/categories", nil, 200, &categories)
	b.call("GET", "/metadata/groups?categoryId="+url.QueryEscape(category.ID), nil, 200, &groups)
	if len(categories.Data) != 1 || categories.Data[0] != category || len(groups.Data) != 1 || groups.Data[0] != group {
		b.t.Fatal("Metadata organization readback mismatch")
	}
	var saved c.CurrentDefinition
	b.call("GET", "/metadata/definitions/"+url.PathEscape(draft.Definition.ID)+"/draft", nil, 200, &saved)
	if !reflect.DeepEqual(saved, draft) {
		b.t.Fatal("Metadata draft or ETag changed on readback")
	}
}

func (b *metadataProcessBrowser) logout() {
	b.t.Helper()
	b.call("POST", "/metadata/auth/logout", nil, 204, nil)
	// Reuse the old cookie once to verify server-side revocation.
	b.call("GET", "/metadata/auth/session", nil, 401, nil)
	b.cookie, b.csrf = nil, ""
}
