package data

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"mime"
	"net/url"
	"strconv"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type propertyImageSample struct {
	name, mediaType string
	data            []byte
}

func propertyImagePNG(t *testing.T, width, height, size int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	if size == 0 {
		return buf.Bytes()
	}
	// Insert a private ancillary chunk before IEND so both size cases are valid PNGs.
	const overhead = 12 // length, type and CRC
	end := buf.Len() - overhead
	if size < buf.Len()+overhead {
		t.Fatal("requested PNG size is too small")
	}
	out := make([]byte, size)
	copy(out, buf.Bytes()[:end])
	chunk := out[end : size-overhead]
	binary.BigEndian.PutUint32(chunk, uint32(len(chunk)-overhead))
	copy(chunk[4:], "paDd")
	binary.BigEndian.PutUint32(chunk[len(chunk)-4:], crc32.ChecksumIEEE(chunk[4:len(chunk)-4]))
	copy(out[size-overhead:], buf.Bytes()[end:])
	return out
}

func TestPlatformPropertyFileImage(t *testing.T) {
	const limit = 4 << 20
	var jpg, gifBuf bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewGray(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	if err := gif.Encode(&gifBuf, image.NewGray(image.Rect(0, 0, 1, 4096)), nil); err != nil {
		t.Fatal(err)
	}
	single := []propertyImageSample{{"主图.png", "image/png", propertyImagePNG(t, 4096, 1, limit)}}
	list := []propertyImageSample{
		{"first.jpg", "image/jpeg", jpg.Bytes()},
		{"第二张.gif", "image/gif", gifBuf.Bytes()},
	}
	invalid := []struct {
		name   string
		data   []byte
		status int
		code   string
	}{
		{"text", []byte("not an image"), 422, "invalid_file"},
		{"signature", []byte("\x89PNG\r\n\x1a\n"), 422, "invalid_image"},
		{"truncated", single[0].data[:33], 422, "invalid_image"}, // Valid IHDR without pixel data.
		{"wide", propertyImagePNG(t, 4097, 1, 0), 422, "invalid_image"},
		{"tall", propertyImagePNG(t, 1, 4097, 0), 422, "invalid_image"},
		{"oversize", propertyImagePNG(t, 4096, 1, limit+1), 400, "invalid_file_body"},
	}
	check := func(t *testing.T, driver string, kind c.FilePropertyKind, samples []propertyImageSample) {
		f, row, field := newFileFixture(t, driver, kind)
		etag := row.ETag
		for _, sample := range samples {
			w := fileCall(f, "PUT", row.ID, field, "?name="+url.QueryEscape(sample.name), etag, sample.data)
			if w.Code != 204 {
				t.Fatalf("upload %s: HTTP %d, want 204", sample.mediaType, w.Code)
			}
			next := fileETag(t, w)
			if next == etag {
				t.Fatal("image upload did not change ETag")
			}
			etag = next
		}

		before := fileCounts(t, f)
		for _, bad := range invalid {
			w := fileCall(f, "PUT", row.ID, field, "?name=bad.png", etag, bad.data)
			if w.Code != bad.status || mutationDecode[c.Error](t, w).Code != bad.code {
				t.Fatalf("%s: HTTP %d, want %d %s", bad.name, w.Code, bad.status, bad.code)
			}
		}
		stored := mutationDecode[c.Instance](t, f.call("GET", "/instances/"+row.ID, nil, "", 200))
		if stored.ETag != etag || fileCounts(t, f) != before {
			t.Fatal("rejected upload changed ETag or file, history or outbox counts")
		}

		var files []c.FileSummary
		if kind == c.FilePropertyImageList {
			var err error
			files, err = parsePropertyFileList(stored.Values[field])
			if err != nil || len(files) != len(samples) {
				t.Fatal("invalid image list")
			}
		} else {
			var value string
			var file c.FileSummary
			if json.Unmarshal(stored.Values[field], &value) != nil || json.Unmarshal([]byte(value), &file) != nil || file.ID != "" {
				t.Fatal("invalid single image summary")
			}
			files = []c.FileSummary{file}
		}
		for i, sample := range samples {
			file := files[i]
			if file.Name != sample.name || file.MediaType != sample.mediaType || file.Size != int64(len(sample.data)) {
				t.Fatalf("unexpected image summary at index %d", i)
			}
			checkPropertyImageReads(t, f, row.ID, field, file.ID, sample)
		}
	}
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			t.Run("image", func(t *testing.T) { check(t, driver, c.FilePropertyImage, single) })
			t.Run("image-list", func(t *testing.T) { check(t, driver, c.FilePropertyImageList, list) })
		})
	}
}

func checkPropertyImageReads(t *testing.T, f *mutationFixture, rowID, field, fileID string, sample propertyImageSample) {
	t.Helper()
	query := url.Values{}
	if fileID != "" {
		query.Set("fileId", fileID)
	}
	for _, disposition := range []string{"attachment", "inline"} {
		if disposition == "inline" {
			query.Set("preview", "1")
		}
		w := fileCall(f, "GET", rowID, field, "?"+query.Encode(), "", nil)
		if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), sample.data) {
			t.Fatalf("%s %s: HTTP %d, expected 200 with original bytes", disposition, sample.mediaType, w.Code)
		}
		h := w.Result().Header
		got, params, err := mime.ParseMediaType(h.Get("Content-Disposition"))
		if err != nil || got != disposition || params["filename"] != sample.name {
			t.Fatalf("%s %s: wrong disposition or filename", disposition, sample.mediaType)
		}
		for key, want := range map[string]string{
			"Content-Type":            sample.mediaType,
			"Content-Length":          strconv.Itoa(len(sample.data)),
			"Cache-Control":           "no-store",
			"Content-Security-Policy": "sandbox; default-src 'none'",
			"X-Content-Type-Options":  "nosniff",
		} {
			if h.Get(key) != want {
				t.Fatalf("%s %s: wrong %s", disposition, sample.mediaType, key)
			}
		}
	}
}
