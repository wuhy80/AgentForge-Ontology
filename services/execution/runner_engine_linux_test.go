package execution

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestLocalEngineUnixSocket(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "engine.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	var images, probes atomic.Int32
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Host != "localhost" {
			t.Errorf("unexpected Engine request: %s %s %s", r.Method, r.Host, r.RequestURI)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case engineImageQuery.path:
			images.Add(1)
			fmt.Fprintf(w, `{"Id":%q,"Os":"linux"}`, engineTestID)
		case engineAbsentQuery.path:
			probes.Add(1)
			query := r.URL.Query()
			filter := query.Get("filters")
			if query.Get("all") != "1" || (filter != fmt.Sprintf(`{"name":[%q]}`, engineAbsentQuery.value) &&
				filter != fmt.Sprintf(`{"name":{%q:true}}`, engineAbsentQuery.value)) {
				t.Errorf("unexpected cleanup query: %s", r.RequestURI)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, "[]")
		default:
			t.Errorf("unexpected Engine path: %s", r.RequestURI)
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer func() {
		server.Close()
		if err := <-done; err != http.ErrServerClosed {
			t.Errorf("serving Engine socket: %v", err)
		}
	}()

	d := &DockerRunner{command: func(_ context.Context, _ string, args ...string) *exec.Cmd {
		t.Fatalf("unexpected Docker CLI fallback: %v", args)
		return nil
	}}
	host := "unix://" + socket
	if err := d.UseLocalEngine(host); err != nil {
		t.Fatal(err)
	}
	if d.engine == nil || d.engine.host != host {
		t.Fatal("runner did not bind to the temporary Unix socket")
	}
	defer d.engine.client.CloseIdleConnections()

	if id, err := d.inspectRuntimeImage(t.Context(), engineTestImage); err != nil || id != engineTestID {
		t.Fatalf("inspectRuntimeImage = %q, %v, want %q", id, err, engineTestID)
	}
	if err := d.cleanup(t.Context(), engineTestName, true); err != nil || d.cleanupPending() {
		t.Fatalf("cleanup err=%v pending=%t", err, d.cleanupPending())
	}
	if images.Load() != 1 || probes.Load() != 1 {
		t.Fatalf("got %d image queries and %d cleanup probes, want one each", images.Load(), probes.Load())
	}
}
