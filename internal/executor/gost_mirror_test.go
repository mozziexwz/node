package executor

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Each mirror is judged on its own answer: an archive range is OK, an HTML
// page or an error status is not.
func TestProbeGostMirrorClassifiesAnswers(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok/archive.tar.gz":
			if r.Header.Get("Range") != "bytes=0-1023" {
				t.Errorf("range header %q", r.Header.Get("Range"))
			}
			w.Header().Set("Content-Type", "application/gzip")
			w.WriteHeader(206)
			_, _ = w.Write(make([]byte, 1024))
		case "/html/archive.tar.gz":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html>blocked</html>"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := server.Client()
	for mirror, want := range map[string]MirrorProbeResult{
		server.URL + "/ok":      {OK: true, Status: 206},
		server.URL + "/html":    {Status: 200, Reason: "html"},
		server.URL + "/missing": {Status: 404, Reason: "http"},
	} {
		got := probeGostMirror(context.Background(), client, mirror, "/archive.tar.gz")
		if got.Mirror != mirror || got.OK != want.OK || got.Status != want.Status || got.Reason != want.Reason {
			t.Errorf("%s: %+v, want %+v", mirror, got, want)
		}
	}
}

func TestMirrorBatchClosesIdleConnections(t *testing.T) {
	closed := make(chan struct{}, 3)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.WriteHeader(206)
		_, _ = w.Write(make([]byte, 1024))
	}))
	server.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			closed <- struct{}{}
		}
	}
	server.StartTLS()
	defer server.Close()
	for i := 0; i < 3; i++ {
		results := probeMirrorBatch(context.Background(), server.Client(), []string{server.URL}, "/archive.tar.gz")
		if len(results) != 1 || !results[0].OK {
			t.Fatalf("incomplete round: %+v", results)
		}
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d retained an idle connection", i)
		}
	}
}
