package data

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPlatformPropertyFileRace(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			f, row, fieldID := newFileFixture(t, driver, c.FilePropertyAttachment)
			path := "/instances/" + row.ID
			base := fileCounts(t, f)
			// Keep the expected bytes immutable and independent of each request
			// body, including when rechecking the winner after rollback.
			type upload struct{ name, data string }
			put := func(file upload, etag string) *httptest.ResponseRecorder {
				return fileCall(f, "PUT", row.ID, fieldID, "?name="+file.name, etag, []byte(file.data))
			}
			committedETag := func(w *httptest.ResponseRecorder, previous string) string {
				t.Helper()
				if w.Code != 204 {
					t.Fatalf("attachment PUT returned HTTP %d, want 204", w.Code)
				}
				etag := fileETag(t, w)
				if etag == "" || etag == previous {
					t.Fatal("attachment PUT did not advance the row ETag")
				}
				return etag
			}
			check := func(file upload, etag string, writes int) c.RecordHistoryPage {
				want := [3]int{1, base[1] + writes, base[2] + writes}
				if got := fileCounts(t, f); got != want {
					t.Fatalf("file/history/outbox counts %v, want %v", got, want)
				}
				read := f.call("GET", path, nil, "", 200)
				current := mutationDecode[c.Instance](t, read)
				if current.ETag != etag || read.Header().Get("ETag") != `"`+etag+`"` {
					t.Fatal("row ETag differs from the last committed PUT")
				}
				var encoded string
				var summary c.FileSummary
				expected := c.FileSummary{Name: file.name, MediaType: http.DetectContentType([]byte(file.data)), Size: int64(len(file.data))}
				if json.Unmarshal(current.Values[fieldID], &encoded) != nil || json.Unmarshal([]byte(encoded), &summary) != nil || summary != expected {
					t.Fatal("row summary differs from the committed attachment")
				}
				download := fileCall(f, "GET", row.ID, fieldID, "", "", nil)
				if download.Code != 200 || download.Body.String() != file.data {
					t.Fatalf("attachment download differs from committed PUT (HTTP %d, writes=%d, size=%d)", download.Code, writes, download.Body.Len())
				}
				history := mutationDecode[c.RecordHistoryPage](t, f.call("GET", path+"/history", nil, "", 200))
				if history.CurrentETag != etag || len(history.Data) != writes+1 || history.Data[0].Operation != c.RecordHistoryUpdate ||
					!reflect.DeepEqual(history.Data[0].ChangedFieldIDs, []string{fieldID}) {
					t.Fatalf("attachment history disagrees with the committed row (count=%d, etagMatch=%t)", len(history.Data), history.CurrentETag == etag)
				}
				return history
			}

			seed := upload{"initial.txt", "initial"}
			shared := committedETag(put(seed, row.ETag), row.ETag)
			check(seed, shared, 1)

			files := [2]upload{{"first.txt", "first"}, {"second.bin", "\x00\x01\x02\x03"}}
			var responses [2]*httptest.ResponseRecorder
			var ready, done sync.WaitGroup
			ready.Add(len(files))
			for i := range files {
				// One admission queue per simulated process, one shared database.
				client := independentDataTestHandler(f.core.cfg)
				done.Go(func() {
					ready.Done()
					ready.Wait()
					responses[i] = serveFileCall(f, client, "PUT", row.ID, fieldID, "?name="+files[i].name, shared, []byte(files[i].data))
				})
			}
			done.Wait()
			winner := 0
			if responses[1].Code == 204 {
				winner = 1
			}
			if responses[winner].Code != 204 || responses[1-winner].Code != 412 {
				t.Fatalf("concurrent replacements returned HTTP %d and %d, want one 204 and one 412", responses[0].Code, responses[1].Code)
			}
			etag := committedETag(responses[winner], shared)
			before := check(files[winner], etag, 2)

			replacement := upload{"retry.txt", "replacement"}
			restore := f.failApprovalInserts("af_data_outbox")
			failed := put(replacement, etag)
			restore()
			if failed.Code != 500 {
				t.Fatalf("outbox failure returned HTTP %d, want 500", failed.Code)
			}
			if after := check(files[winner], etag, 2); !reflect.DeepEqual(before, after) {
				t.Fatal("failed attachment replacement changed record history")
			}
			next := committedETag(put(replacement, etag), etag)
			check(replacement, next, 3)
		})
	}
}
