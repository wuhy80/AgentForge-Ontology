package data

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPlatformPropertyFileList(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			f, row, fieldID := newFileFixture(t, driver, c.FilePropertyAttachmentList)
			path := "/instances/" + row.ID
			etag := row.ETag
			write := func(method, query string, data []byte) {
				t.Helper()
				w := fileCall(f, method, row.ID, fieldID, query, etag, data)
				if w.Code != 204 {
					t.Fatalf("%s attachment: HTTP %d, want 204", method, w.Code)
				}
				next := fileETag(t, w)
				if next == etag {
					t.Fatalf("%s did not change the row ETag", method)
				}
				etag = next
			}
			readList := func() []c.FileSummary {
				t.Helper()
				current := mutationDecode[c.Instance](t, f.call("GET", path, nil, "", 200))
				if current.ETag != etag {
					t.Fatal("row ETag differs from the last successful write")
				}
				raw := current.Values[fieldID]
				files, err := parsePropertyFileList(raw)
				if err != nil || len(files) == 0 && string(raw) != "null" {
					t.Fatal("expected ordered attachment summaries or null")
				}
				return files
			}

			var files []c.FileSummary
			contentByID := make(map[string][]byte)
			for i := range 10 {
				name := fmt.Sprintf("sample-%d.txt", i)
				data := bytes.Repeat([]byte("x"), i+1)
				write("PUT", "?name="+name, data)
				got := readList()
				if len(got) != i+1 || !slices.Equal(got[:i], files) {
					t.Fatalf("append %d changed prior summaries or order", i+1)
				}
				if got[i].Name != name || got[i].MediaType != "text/plain; charset=utf-8" || got[i].Size != int64(len(data)) {
					t.Fatalf("incorrect summary for attachment %d", i+1)
				}
				contentByID[got[i].ID] = data
				files = got
			}

			before := fileCounts(t, f)
			if before[0] != 10 {
				t.Fatalf("stored %d attachments, want 10", before[0])
			}
			overflow := fileCall(f, "PUT", row.ID, fieldID, "?name=extra.txt", etag, []byte("extra"))
			if overflow.Code != 422 || mutationDecode[c.Error](t, overflow).Code != "file_limit" {
				t.Fatalf("eleventh attachment: HTTP %d, want 422 file_limit", overflow.Code)
			}
			for _, tc := range []struct {
				query        string
				deleteStatus int
			}{
				{"", 422},
				{"?fileId=invalid", 422},
				{"?fileId=" + c.NewID(), 404},
			} {
				if w := fileCall(f, "GET", row.ID, fieldID, tc.query, "", nil); w.Code != 404 {
					t.Fatalf("GET with wrong file ID: HTTP %d, want 404", w.Code)
				}
				if w := fileCall(f, "DELETE", row.ID, fieldID, tc.query, etag, nil); w.Code != tc.deleteStatus {
					t.Fatalf("DELETE with wrong file ID: HTTP %d, want %d", w.Code, tc.deleteStatus)
				}
			}
			if !slices.Equal(readList(), files) || fileCounts(t, f) != before {
				t.Fatal("rejected requests changed summaries, content count, history or outbox")
			}

			for len(files) > 0 {
				i := len(files) / 2
				query := "?fileId=" + files[i].ID
				w := fileCall(f, "GET", row.ID, fieldID, query, "", nil)
				if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), contentByID[files[i].ID]) {
					t.Fatalf("download by ID with %d attachments failed: HTTP %d", len(files), w.Code)
				}
				write("DELETE", query, nil)
				files = slices.Delete(files, i, i+1)
				if !slices.Equal(readList(), files) || fileCounts(t, f)[0] != len(files) {
					t.Fatalf("deleting by ID did not preserve the %d remaining attachments", len(files))
				}
				if w := fileCall(f, "GET", row.ID, fieldID, query, "", nil); w.Code != 404 {
					t.Fatalf("GET after attachment deletion: HTTP %d, want 404", w.Code)
				}
			}

			write("PUT", "?name=first.txt", []byte("one"))
			write("PUT", "?name=second.txt", []byte("two"))
			if fileCounts(t, f)[0] != 2 {
				t.Fatal("expected two attachments before row deletion")
			}
			f.call("DELETE", path, nil, etag, 204)
			f.call("GET", path, nil, "", 404)
			if fileCounts(t, f)[0] != 0 {
				t.Fatal("row deletion left attachment content behind")
			}
		})
	}
}
