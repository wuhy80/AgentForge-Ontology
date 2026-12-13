package data

import "testing"

func TestSnapshotObservationTimeDoesNotHideContentChanges(t *testing.T) {
	first := []byte(`{"asOf":"2020-01-01T00:00:00.000000Z","data":[],"fields":[],"hasMore":false}`)
	next := []byte(`{"asOf":"2020-01-02T00:00:00.000000Z","data":[],"fields":[],"hasMore":false}`)
	if !sameSnapshotContent(first, next) {
		t.Fatal("unchanged result became stale with passage of time")
	}
	changed := []byte(`{"asOf":"2020-01-02T00:00:00.000000Z","data":[{"id":"new","schemaId":"model","values":{},"etag":"tag"}],"fields":[],"hasMore":false}`)
	if sameSnapshotContent(first, changed) {
		t.Fatal("natural interval transition content change was hidden")
	}
}
