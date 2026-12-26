package data

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func newFileFixture(t *testing.T, driver string, kind c.FilePropertyKind) (*mutationFixture, c.Instance, string) {
	t.Helper()
	id := c.NewID()
	f := newPlatformMutationFixture(t, driver, func(d *c.Definition) {
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: id, Name: "文件", DataType: "longtext", Nullable: true, FileKind: kind})
	})
	t.Cleanup(func() {
		if _, err := f.engine.DB().Exec(f.core.platformBind("DELETE FROM af_data_property_files WHERE tenant_id=?"), f.p.TenantID); err != nil {
			t.Error(err)
		}
	})
	return f, f.create("file-row"), id
}

func fileCall(f *mutationFixture, method, rowID, fieldID, query, etag string, data []byte) *httptest.ResponseRecorder {
	return serveFileCall(f, f.handler, method, rowID, fieldID, query, etag, data)
}

func serveFileCall(f *mutationFixture, client http.Handler, method, rowID, fieldID, query, etag string, data []byte) *httptest.ResponseRecorder {
	path := "/data/schemas/" + f.current.Definition.ID + "/instances/" + rowID + "/files/" + fieldID + query
	r := httptest.NewRequest(method, path, bytes.NewReader(data))
	if etag != "" {
		r.Header.Set("If-Match", strconv.Quote(etag))
	}
	r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
	w := httptest.NewRecorder()
	client.ServeHTTP(w, r)
	return w
}

func fileETag(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	etag, err := mutationETag(w.Header().Get("ETag"))
	if err != nil {
		t.Fatalf("HTTP %d without strong row ETag", w.Code)
	}
	return etag
}

func fileCounts(t *testing.T, f *mutationFixture) [3]int {
	t.Helper()
	var counts [3]int
	for i, table := range []string{"af_data_property_files", "af_data_record_history", "af_data_outbox"} {
		q := f.core.platformBind("SELECT COUNT(*) FROM " + table + " WHERE tenant_id=?")
		if err := f.engine.DB().QueryRow(q, f.p.TenantID).Scan(&counts[i]); err != nil {
			t.Fatal(err)
		}
	}
	return counts
}

func TestPlatformPropertyFileAuthorization(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			f, row, id := newFileFixture(t, driver, c.FilePropertyAttachment)
			path := "/instances/" + row.ID
			etag := row.ETag
			data := []byte{0, 255, 1, 2, 3}
			upload := func(status int) {
				t.Helper()
				w := fileCall(f, "PUT", row.ID, id, "?name=doc.bin", etag, data)
				if w.Code != status {
					t.Fatalf("PUT HTTP %d, want %d", w.Code, status)
				}
				if status == 204 {
					etag = fileETag(t, w)
				}
			}
			dept := func(value string) *c.Expression {
				return &c.Expression{Field: testFieldDept, Op: "eq", Value: raw(value)}
			}
			baseline := fileCounts(t, f)
			f.call("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{id: raw("content")}}, etag, 422)
			if w := fileCall(f, "PUT", row.ID, id, "?name=doc.bin", "", data); w.Code != 428 {
				t.Fatalf("missing If-Match: HTTP %d", w.Code)
			}
			grant := c.Decision{Allow: true, State: "files", ReadFields: []string{"*"}, WriteFields: []string{testFieldCode}}
			f.policy["instance.patch"] = grant
			upload(403)
			grant.WriteFields = []string{id}
			grant.RowFilter = dept("D2")
			f.policy["instance.patch"] = grant
			upload(404)
			grant.RowFilter = dept("D1")
			grant.NewRowFilter = dept("D2")
			f.policy["instance.patch"] = grant
			upload(403)
			grant.NewRowFilter = dept("D1")
			f.policy["instance.patch"] = grant
			setFixtureQuality(t, f, []c.DataQualityRule{qualityAssertion("部门要求", testFieldDept, "eq", "D2", true)})
			upload(422)
			if fileCounts(t, f) != baseline {
				t.Fatal("rejected file upload left a side effect")
			}
			setFixtureQuality(t, f, []c.DataQualityRule{qualityAssertion("部门要求", testFieldDept, "eq", "D1", true)})
			upload(204)
			download := func(status int) {
				t.Helper()
				w := fileCall(f, "GET", row.ID, id, "?preview=1", "", nil)
				if w.Code != status {
					t.Fatalf("GET HTTP %d, want %d", w.Code, status)
				}
				if status == 200 && (!bytes.Equal(w.Body.Bytes(), data) || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment;")) {
					t.Fatal("incorrect attachment content or disposition")
				}
			}
			f.policy["instance.read"] = c.Decision{Allow: true, ReadFields: []string{testFieldCode}, State: "files"}
			download(404)
			f.policy["instance.read"] = c.Decision{Allow: true, ReadFields: []string{id}, RowFilter: dept("D2"), State: "files"}
			download(404)
			f.policy["instance.read"] = c.Decision{Allow: true, ReadFields: []string{id}, RowFilter: dept("D1"), State: "files"}
			download(200)
			if w := fileCall(f, "DELETE", row.ID, id, "", row.ETag, nil); w.Code != 412 {
				t.Fatalf("stale delete: HTTP %d", w.Code)
			}
			download(200)
			w := fileCall(f, "DELETE", row.ID, id, "", etag, nil)
			if w.Code != 204 || fileETag(t, w) == etag || fileCounts(t, f)[0] != 0 {
				t.Fatalf("delete attachment: HTTP %d", w.Code)
			}
			download(404)
		})
	}
}
