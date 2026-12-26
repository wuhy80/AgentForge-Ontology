package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	_ "modernc.org/sqlite"
)

// SQLiteRegistry is immutable after startup. Only the operator chooses files.
// Each must be dedicated to one tenant, with no shared physical aliases.
type SQLiteRegistry struct{ sources []sqliteSource }
type sqliteSource struct {
	AllowLinkWrites bool   `json:"allowLinkWrites,omitempty"`
	AllowWrites     bool   `json:"allowWrites,omitempty"`
	AllowMapping    bool   `json:"allowMapping,omitempty"`
	Tenant          string `json:"tenantId"`
	ID              string `json:"id"`
	Name            string `json:"name"`
	Path            string `json:"path"`
	file            os.FileInfo
}
type sqliteSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

var sqliteID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func ParseSQLiteSources(raw string) (*SQLiteRegistry, error) {
	reg := &SQLiteRegistry{}
	if raw == "" {
		return reg, nil
	}
	invalid := errors.New("SQLite 来源配置无效，请核对租户、标识、名称及独立本地数据库文件")
	if len(raw) > 65536 || !utf8.ValidString(raw) {
		return nil, invalid
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&reg.sources) != nil || dec.Decode(new(any)) != io.EOF || reg.sources == nil || len(reg.sources) > 64 {
		return nil, invalid
	}
	for i := range reg.sources {
		s := &reg.sources[i]
		if s.AllowLinkWrites && !s.AllowWrites || s.AllowWrites && !s.AllowMapping || !sqliteID.MatchString(s.ID) || s.Tenant == "" || len(s.Tenant) > 128 || strings.TrimSpace(s.Tenant) != s.Tenant || strings.IndexFunc(s.Tenant, unicode.IsControl) >= 0 ||
			s.Name == "" || strings.TrimSpace(s.Name) != s.Name || utf8.RuneCountInString(s.Name) > 128 || strings.IndexFunc(s.Name, unicode.IsControl) >= 0 ||
			!filepath.IsAbs(s.Path) || strings.HasPrefix(filepath.ToSlash(s.Path), "//") {
			return nil, invalid
		}
		// Check before opening to avoid blocking on a local named pipe.
		stat, err := os.Stat(s.Path)
		if err != nil || !stat.Mode().IsRegular() {
			return nil, invalid
		}
		file, err := os.Open(s.Path)
		if err != nil {
			return nil, invalid
		}
		info, err := file.Stat()
		if err != nil || !os.SameFile(stat, info) {
			file.Close()
			return nil, invalid
		}
		var magic [16]byte
		_, err = io.ReadFull(file, magic[:])
		file.Close()
		if err != nil || string(magic[:]) != "SQLite format 3\x00" {
			return nil, invalid
		}
		s.file = info
		for _, prev := range reg.sources[:i] {
			if os.SameFile(prev.file, info) || (prev.Tenant == s.Tenant && (s.ID == prev.ID || s.Name == prev.Name)) {
				return nil, invalid
			}
		}
	}
	return reg, nil
}

func (s sqliteSource) current() bool {
	info, err := os.Stat(s.Path)
	return err == nil && os.SameFile(info, s.file)
}

func (s sqliteSource) mappingSource() c.DataSource {
	return c.DataSource{ID: "sqlite:" + s.ID, TenantID: s.Tenant, Name: s.Name, Driver: "sqlite", SQLiteWritable: s.AllowWrites, SQLiteLinkWrites: s.AllowLinkWrites, Database: "main", TenantIsolation: "dedicated", Enabled: true, ETag: digest(s)}
}

func (s sqliteSource) open(ctx context.Context) (*sql.DB, error) {
	return s.openMode(ctx, false)
}

func (h *handler) sqliteMappingSource(tenant, id string) (sqliteSource, bool) {
	if h != nil && h.cfg.SQLiteSources != nil {
		for _, s := range h.cfg.SQLiteSources.sources {
			if s.AllowMapping && s.Tenant == tenant && "sqlite:"+s.ID == id {
				return s, true
			}
		}
	}
	return sqliteSource{}, false
}

func (h *handler) sqliteWritable(tenant, id string) bool {
	s, ok := h.sqliteMappingSource(tenant, id)
	return ok && s.AllowWrites
}

func (s sqliteSource) openMode(ctx context.Context, writable bool) (*sql.DB, error) {
	unavailable := problem(503, "sqlite_unavailable", "SQLite 文件已更换或无法读取，请联系部署方核对")
	if !s.current() {
		return nil, unavailable
	}
	path := filepath.ToSlash(s.Path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=trusted_schema(0)&_pragma=busy_timeout(500)"}
	if writable && s.AllowWrites && s.AllowMapping {
		uri.RawQuery = "mode=rw&_txlock=immediate&_pragma=trusted_schema(0)&_pragma=foreign_keys(1)&_pragma=busy_timeout(3000)"
	}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, unavailable
	}
	db.SetMaxOpenConns(1)
	if err = db.PingContext(ctx); err != nil || !s.current() {
		db.Close()
		return nil, unavailable
	}
	return db, nil
}

func (s sqliteSource) read(ctx context.Context, table string) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	db, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	unavailable := problem(503, "sqlite_unavailable", "SQLite 文件已更换或无法读取，请联系部署方核对")
	var result any
	if table == "" {
		var tables []sqliteTable
		tables, err = sqliteTables(ctx, db)
		result = map[string]any{"data": tables}
	} else {
		result, err = sqlitePreview(ctx, db, table)
	}
	if !s.current() {
		return nil, unavailable
	}
	if err != nil {
		var public *apiError
		if errors.As(err, &public) {
			return nil, public
		}
		return nil, unavailable
	}
	return result, nil
}

func (h *handler) sqliteSourcesHTTP(w http.ResponseWriter, r *http.Request) error {
	p, err := h.sourceAdmin(r)
	if err != nil {
		return err
	}
	if err = h.sourceOverviewSession(r, p); err != nil {
		return err
	}
	var sources []sqliteSource
	if reg := h.cfg.SQLiteSources; reg != nil {
		sources = reg.sources
	}
	id := r.PathValue("id")
	summaries := make([]sqliteSummary, 0)
	var selected *sqliteSource
	for i := range sources {
		s := &sources[i]
		if s.Tenant != p.TenantID {
			continue
		}
		summaries = append(summaries, sqliteSummary{s.ID, s.Name})
		if s.ID == id {
			selected = s
		}
	}
	if id == "" {
		writeJSON(w, 200, map[string]any{"data": summaries})
		return nil
	}
	if selected == nil {
		return problem(404, "sqlite_not_found", "未找到 SQLite 来源")
	}
	table := ""
	if strings.HasSuffix(r.URL.Path, "/preview") {
		query, e := url.ParseQuery(r.URL.RawQuery)
		if e != nil || len(query) != 1 || len(query["table"]) != 1 || query.Get("table") == "" {
			return problem(400, "invalid_sqlite_table", "请指定一个表名")
		}
		table = query.Get("table")
	}
	result, err := selected.read(r.Context(), table)
	if err != nil {
		return err
	}
	if err = h.sourceOverviewSession(r, p); err != nil {
		return err
	}
	writeJSON(w, 200, result)
	return nil
}
