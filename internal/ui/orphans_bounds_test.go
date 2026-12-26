package ui

import (
	"bytes"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
)

// quietLogs drops the server's log for a test whose removal errors are megabytes
// long: go test -v printed 138 MB of them, and the CI runner stopped answering.
func quietLogs(t *testing.T) {
	t.Helper()
	setLogger(t, slog.New(slog.DiscardHandler))
}

// setLogger makes logger the default for the test. That also redirects the log
// package, which restoring the slog default does not undo.
func setLogger(t *testing.T, logger *slog.Logger) {
	t.Helper()
	previous, writer, flags, prefix := slog.Default(), log.Writer(), log.Flags(), log.Prefix()
	slog.SetDefault(logger)
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(writer)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
	})
}

func TestQuietLogsGivesTheLogPackageItsOutputBack(t *testing.T) {
	var logs bytes.Buffer
	writer := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(writer) })
	t.Run("quiet", quietLogs)
	log.Print("still heard")
	if !strings.Contains(logs.String(), "still heard") {
		t.Fatalf("log output after quietLogs: %q", logs.String())
	}
}

func manyPaths(n int) string {
	return `"dryRun":false,"paths":["/base/a"` + strings.Repeat(`,"/base/b"`, n-1) + `]`
}

func TestListedBoundsTheNumberAndLengthOfPaths(t *testing.T) {
	for _, tt := range []struct {
		name, fields, message string
		status, removed       int
	}{
		{"at the count limit", manyPaths(10000), "", 200, 2},
		{"over the count limit", manyPaths(10001),
			"10001 sent, the limit is 10000 per request; select at most 10000 directories and repeat", 413, 0},
		{"at the length limit", `"dryRun":false,"paths":["/base/a","` + strings.Repeat("x", 4096) + `"]`, "", 200, 1},
		{"over the length limit", `"dryRun":false,"paths":["/base/a","` + strings.Repeat("x", 4097) + `"]`, "4096", 400, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := threeOrphans()
			code, reply := post(t, &Server{agent: agent}, listedURL, listed(testRunID, tt.fields))
			if code != tt.status || len(agent.removedPaths) != tt.removed || !strings.Contains(reply.Error, tt.message) {
				t.Fatalf("status %d (want %d), error %q, removed %v", code, tt.status, reply.Error, agent.removedPaths)
			}
		})
	}
}

func TestListedReportsARepeatedPathOnce(t *testing.T) {
	agent := threeOrphans()
	_, reply := post(t, &Server{agent: agent}, listedURL,
		listed(testRunID, `"dryRun":false,"paths":["/base/b","/base/gone","/base/b","/base/gone","/base/b"]`))
	if !reflect.DeepEqual(reply.codes(), []string{"deleted", "not_found"}) || reply.Cleaned != 1 ||
		reply.Results[0].Path != "/base/b" || reply.Results[1].Path != "/base/gone" {
		t.Fatalf("reply %+v", reply)
	}
}

// Runs in progress count toward the run bound: a new ID is refused, a known one
// still waits for its result.
func TestListedRefusesANewRunWhenTooManyAreInProgress(t *testing.T) {
	agent := &gatedAgent{fakeAgent: threeOrphans(), entered: make(chan struct{}), release: make(chan struct{})}
	srv := &Server{agent: agent}
	var wg sync.WaitGroup
	serve := func(id string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, listedURL, strings.NewReader(listed(id, `"paths":["/base/a"]`)))
			srv.routes().ServeHTTP(w, r)
		}()
		return w
	}
	id := func(i int) string { return "run-000000000000-" + strconv.Itoa(i) }
	for i := range cleanupRunsMax {
		serve(id(i))
	}
	for deadline := time.Now().Add(5 * time.Second); agent.scans.Load() < cleanupRunsMax; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("only %d runs started", agent.scans.Load())
		}
	}
	refused := serve(id(cleanupRunsMax))
	repeat := serve(id(0))
	time.Sleep(50 * time.Millisecond)
	scans := agent.scans.Load()
	close(agent.release)
	wg.Wait()

	var reply cleanupReply
	decodeJSON(t, refused.Body, &reply)
	if refused.Code != http.StatusTooManyRequests || reply.Code != "too_many_runs" || reply.Error == "" || scans != cleanupRunsMax {
		t.Fatalf("new run: %d %+v after %d scans", refused.Code, reply, scans)
	}
	if repeat.Code != http.StatusOK || !strings.Contains(repeat.Body.String(), "would_delete") {
		t.Fatalf("repeat: %d %s", repeat.Code, repeat.Body)
	}
}

// An answer above the size bound is not kept in full; its repeat says what the
// run did and does not run it again.
func TestListedOversizedAnswerIsRememberedCompactly(t *testing.T) {
	quietLogs(t)
	agent := threeOrphans()
	agent.removeErr = errors.New(strings.Repeat("x", cleanupRunsMaxSize))
	srv := &Server{agent: agent}
	body := listed(testRunID, `"dryRun":false,"paths":["/base/a","/base/gone"]`)

	code, first := post(t, srv, listedURL, body)
	if code != http.StatusOK || !reflect.DeepEqual(first.codes(), []string{"failed", "not_found"}) {
		t.Fatalf("first: %d %v", code, first.codes())
	}
	if srv.cleanupRuns.size > 1024 {
		t.Fatalf("%d bytes kept", srv.cleanupRuns.size)
	}
	agent.removeErr = nil
	code, again := post(t, srv, listedURL, body)
	if code != http.StatusOK || again.Code != "result_too_large" || again.Results != nil || again.Cleaned != 0 ||
		!strings.Contains(again.Error, "already finished: 0 deleted, 2 not deleted") || len(agent.removedPaths) != 0 {
		t.Fatalf("repeat: %d %+v, removed %v", code, again, agent.removedPaths)
	}
}

func TestListedRecordSizeFollowsEviction(t *testing.T) {
	quietLogs(t)
	agent := threeOrphans()
	now := time.Unix(1000, 0)
	srv := &Server{agent: agent, now: func() time.Time { return now }}
	check := func() {
		t.Helper()
		total := 0
		for _, run := range srv.cleanupRuns.byID {
			total += len(run.body)
		}
		if srv.cleanupRuns.size != total || total > cleanupRunsMaxSize {
			t.Fatalf("size %d, records hold %d", srv.cleanupRuns.size, total)
		}
	}
	for i := range cleanupRunsMax + 3 {
		if i == 5 {
			agent.removeErr = errors.New(strings.Repeat("x", cleanupRunsMaxSize))
		} else {
			agent.removeErr = errors.New(strings.Repeat("x", i<<20%(7<<20)))
		}
		post(t, srv, listedURL, listed("run-000000000000-"+strconv.Itoa(i), `"dryRun":false,"paths":["/base/a"]`))
		check()
	}
	now = now.Add(cleanupRunTTL)
	post(t, srv, listedURL, listed(testRunID, `"paths":[]`))
	check()
	if len(srv.cleanupRuns.byID) != 1 {
		t.Fatalf("%d records", len(srv.cleanupRuns.byID))
	}
}

func TestCleanupBoundsItsBody(t *testing.T) {
	for _, tt := range []struct {
		name, body, message string
		status, removed     int
	}{
		{"oversized value", `{"dryRun":false,"x":"` + strings.Repeat("x", 64<<10) + `"}`, "request body too large", 413, 0},
		{"oversized padding", `{"dryRun":false}` + strings.Repeat(" ", 64<<10), "request body too large", 413, 0},
		{"within the bound", `{"dryRun":false}` + strings.Repeat(" ", 32<<10), "", 200, 2},
		{"trailing data as before", `{"dryRun":false}x`, "", 200, 2},
		{"empty as before", "", "invalid request body", 400, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := threeOrphans()
			code, reply := post(t, &Server{agent: agent}, "/api/orphans/cleanup", tt.body)
			if code != tt.status || reply.Error != tt.message || len(agent.removedPaths) != tt.removed {
				t.Fatalf("status %d (want %d), error %q, removed %v", code, tt.status, reply.Error, agent.removedPaths)
			}
		})
	}
}

func TestScanAndSingleDeleteReportAFailedScan(t *testing.T) {
	for url, body := range map[string]string{"/api/orphans/scan": "", "/api/orphans/delete": `{"path":"/base/a"}`} {
		agent := threeOrphans()
		agent.listErr = errors.New("list PVs: boom")
		agent.orphans = nil
		code, reply := post(t, &Server{agent: agent, client: fake.NewSimpleClientset()}, url, body)
		if code != http.StatusInternalServerError || reply.Error != "list PVs: boom" || len(agent.removedPaths) != 0 {
			t.Errorf("%s: status %d, reply %+v", url, code, reply)
		}
	}
}
