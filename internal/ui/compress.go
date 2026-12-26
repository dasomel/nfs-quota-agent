package ui

import (
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// compressMin is the smallest body worth compressing. Every handler writes its
// answer in one Write, so the first Write says how long it is without buffering.
const compressMin = 1024

// D50: GET answers are gzipped for clients that ask, which leaves the JSON and
// the API as they are. Rejected: server-side paging, which moves the page's
// filter, sort, counts and export into a versioned API. Cost: CPU on the NFS
// server and a gzip writer per large answer (BestSpeed takes about half the
// default level's time for a somewhat larger body); it shortens the transfer,
// not the time to build the answer. Escape hatch: send no Accept-Encoding.
//
// Compression leaks a secret (BREACH) when it sits in one body with input an
// attacker chose. No answer holds a credential: the token arrives in the
// Authorization header and is never written back, and there is no cookie or
// CSRF token, so another site cannot make an authenticated request. The query
// values some answers repeat can only be sent by whoever may read the whole
// answer. Volume and file names that tenants choose sit beside other tenants'
// names; inferring those needs the sizes of the operator's own traffic. A proxy
// that signs requests in with a cookie changes this: have it strip
// Accept-Encoding.
func compressAnswers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Add("Vary", "Accept-Encoding")
		if !acceptsGzip(r.Header.Values("Accept-Encoding")) {
			next.ServeHTTP(w, r)
			return
		}
		cw := &compressWriter{ResponseWriter: w}
		next.ServeHTTP(cw, r)
		// Not deferred: after a panic a finished stream would pass off a cut
		// answer as whole.
		cw.finish()
	})
}

// acceptsGzip reports whether gzip is named and not refused with q=0. "*" alone
// gets the plain answer, which is always allowed.
func acceptsGzip(headers []string) bool {
	for _, part := range strings.Split(strings.Join(headers, ","), ",") {
		coding, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(coding), "gzip") {
			continue
		}
		for _, param := range strings.Split(params, ";") {
			name, value, found := strings.Cut(param, "=")
			if !found || !strings.EqualFold(strings.TrimSpace(name), "q") {
				continue
			}
			q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			return err == nil && q > 0
		}
		return true
	}
	return false
}

// compressWriter holds the status back until the first Write, which decides
// whether the answer is compressed.
type compressWriter struct {
	http.ResponseWriter
	status int
	body   io.Writer // nil until the header is sent
}

func (w *compressWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *compressWriter) Write(p []byte) (int, error) {
	if w.body == nil {
		w.start(len(p))
	}
	return w.body.Write(p)
}

func (w *compressWriter) start(length int) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.body = w.ResponseWriter
	h := w.Header()
	// Without a Content-Type net/http would sniff the compressed bytes.
	if length >= compressMin && h.Get("Content-Encoding") == "" && h.Get("Content-Type") != "" &&
		w.status != http.StatusNoContent && w.status != http.StatusNotModified {
		h.Set("Content-Encoding", "gzip")
		h.Del("Content-Length")
		// BestSpeed is a valid level, the only error there is.
		w.body, _ = gzip.NewWriterLevel(w.ResponseWriter, gzip.BestSpeed)
	}
	w.ResponseWriter.WriteHeader(w.status)
}

func (w *compressWriter) finish() {
	if zw, ok := w.body.(*gzip.Writer); ok {
		_ = zw.Close() // fails only when the client is gone
	} else if w.body == nil && w.status != 0 {
		w.ResponseWriter.WriteHeader(w.status)
	}
}
