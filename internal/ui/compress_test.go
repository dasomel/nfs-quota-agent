package ui

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func gunzip(t *testing.T, data []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("not gzip: %v\n%.200s", err, data)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gzip body: %v", err)
	}
	return out
}

func serve(h http.Handler, method, target, accept string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	if accept != "" {
		req.Header.Set("Accept-Encoding", accept)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

var large = strings.Repeat(`{"directory":"pvc-0000","status":"ok"}`, 200)

func answering(status int, body string, extra ...string) http.Handler {
	return compressAnswers(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		for i := 0; i+1 < len(extra); i += 2 {
			w.Header().Add(extra[i], extra[i+1])
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		if body != "" {
			_, _ = io.WriteString(w, body)
		}
	}))
}

func TestAnswersAreCompressedOnlyWhenAccepted(t *testing.T) {
	h := answering(0, large)
	for accept, want := range map[string]bool{
		"gzip": true, "GZIP": true, "br, gzip;q=0.5, identity": true, "deflate,gzip": true, "gzip; q=1.0": true,
		"": false, "identity": false, "br": false, "gzip;q=0": false, "gzip; q=0.000": false, "br, gzip;q=0": false,
		"*": false, "x-gzip-not": false, "gzip;q=nonsense": false,
		"gzip;level=1;q=0": false, "gzip; level=1; Q=0.0": false, "gzip;level=1;q=0.5": true, "gzip;level=1": true,
	} {
		w := serve(h, http.MethodGet, "/api/x", accept)
		if got := w.Header().Get("Content-Encoding") == "gzip"; got != want {
			t.Errorf("Accept-Encoding %q: compressed = %v, want %v", accept, got, want)
			continue
		}
		body := w.Body.Bytes()
		if want {
			body = gunzip(t, body)
		}
		if string(body) != large {
			t.Errorf("Accept-Encoding %q: body changed", accept)
		}
		if w.Header().Get("Vary") != "Accept-Encoding" {
			t.Errorf("Accept-Encoding %q: Vary = %q", accept, w.Header().Values("Vary"))
		}
	}
}

func TestCompressedAnswersKeepStatusAndHeaders(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		h := answering(status, large, "X-NFS-Quota-PV-Known", "false", "Vary", "Origin", "Content-Length", fmt.Sprint(len(large)))
		w := serve(h, http.MethodGet, "/api/x", "gzip")
		if w.Code != status || w.Header().Get("X-NFS-Quota-PV-Known") != "false" || w.Header().Get("Content-Type") != "application/json" {
			t.Errorf("status %d: code %d, header %v", status, w.Code, w.Header())
		}
		if vary := strings.Join(w.Header().Values("Vary"), ","); !strings.Contains(vary, "Origin") || !strings.Contains(vary, "Accept-Encoding") {
			t.Errorf("Vary = %q", vary)
		}
		if w.Header().Get("Content-Length") != "" || w.Header().Get("Content-Encoding") != "gzip" {
			t.Errorf("header = %v", w.Header())
		}
		if string(gunzip(t, w.Body.Bytes())) != large {
			t.Error("body changed")
		}
	}
}

func TestSomeAnswersAreNotCompressed(t *testing.T) {
	for name, c := range map[string]struct {
		h      http.Handler
		method string
		status int
		body   string
	}{
		"small":             {answering(0, `{"a":1}`), http.MethodGet, 200, `{"a":1}`},
		"nothing written":   {answering(0, ""), http.MethodGet, 200, ""},
		"status only":       {answering(http.StatusNoContent, ""), http.MethodGet, 204, ""},
		"not modified":      {answering(http.StatusNotModified, ""), http.MethodGet, 304, ""},
		"head":              {answering(0, large), http.MethodHead, 200, large},
		"post":              {answering(http.StatusConflict, large), http.MethodPost, 409, large},
		"already encoded":   {answering(0, large, "Content-Encoding", "br"), http.MethodGet, 200, large},
		"small error reply": {answering(http.StatusForbidden, `{"error":"x"}`), http.MethodGet, 403, `{"error":"x"}`},
	} {
		w := serve(c.h, c.method, "/api/x", "gzip")
		if w.Code != c.status || w.Body.String() != c.body || w.Header().Get("Content-Encoding") == "gzip" {
			t.Errorf("%s: code %d, header %v, %d bytes", name, w.Code, w.Header(), w.Body.Len())
		}
	}
}

// net/http would name the type of an untyped answer from its compressed bytes.
func TestAnswersWithoutAContentTypeAreNotCompressed(t *testing.T) {
	h := compressAnswers(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, large)
	}))
	w := serve(h, http.MethodGet, "/api/x", "gzip")
	if w.Code != http.StatusOK || w.Header().Get("Content-Encoding") != "" || w.Body.String() != large {
		t.Errorf("code %d, header %v, %d bytes", w.Code, w.Header(), w.Body.Len())
	}
}

// similarVolumes is a served export of n directories that differ by name only.
func similarVolumes(t *testing.T, n int) *Server {
	t.Helper()
	healthyReport(t)
	base := t.TempDir()
	for i := range n {
		if err := os.Mkdir(filepath.Join(base, fmt.Sprintf("team-claim-%05d", i)), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return &Server{basePath: base, authToken: "secret"}
}

func TestQuotaAnswerIsCompressedThroughTheRoutes(t *testing.T) {
	h := similarVolumes(t, 200).routes()
	auth := []string{"Authorization", "Bearer secret"}
	plain := serve(h, http.MethodGet, "/api/quotas", "", auth...)
	packed := serve(h, http.MethodGet, "/api/quotas", "gzip", auth...)
	if plain.Code != http.StatusOK || packed.Code != http.StatusOK || plain.Header().Get("Content-Encoding") != "" {
		t.Fatalf("plain %d %v, packed %d", plain.Code, plain.Header(), packed.Code)
	}
	if !bytes.Equal(gunzip(t, packed.Body.Bytes()), plain.Body.Bytes()) {
		t.Error("the compressed answer is not the plain one")
	}
	// Rows repeat their field names, so a floor far below what is measured.
	if packed.Body.Len()*5 > plain.Body.Len() {
		t.Errorf("compressed %d of %d bytes, want under a fifth", packed.Body.Len(), plain.Body.Len())
	}
	if w := serve(h, http.MethodGet, "/", "gzip"); w.Header().Get("Content-Encoding") != "gzip" ||
		string(gunzip(t, w.Body.Bytes())) != dashboardHTML || w.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("index header = %v", w.Header())
	}
	refused := serve(h, http.MethodGet, "/api/quotas", "gzip", "Authorization", "Bearer no")
	if refused.Code != http.StatusUnauthorized || refused.Header().Get("WWW-Authenticate") != "Bearer" ||
		!strings.Contains(refused.Body.String(), "unauthorized") {
		t.Errorf("401 = %d %v %s", refused.Code, refused.Header(), refused.Body)
	}
	cross := serve(h, http.MethodPost, "/api/orphans/cleanup", "gzip", "Sec-Fetch-Site", "cross-site")
	if cross.Code != http.StatusForbidden || cross.Header().Get("Content-Encoding") != "" || !strings.Contains(cross.Body.String(), "cross-origin") {
		t.Errorf("403 = %d %v %s", cross.Code, cross.Header(), cross.Body)
	}
}
