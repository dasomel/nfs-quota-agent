package ui

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
)

const (
	listedURL = "/api/orphans/delete-listed"
	testRunID = "run-0123456789abcdef"
)

type cleanupReply struct {
	Error    string `json:"error"`
	Code     string `json:"code"`
	Scanned  int    `json:"scanned"`
	Orphaned int    `json:"orphaned"`
	Eligible int    `json:"eligible"`
	Skipped  int    `json:"skipped"`
	Cleaned  int    `json:"cleaned"`
	Results  []struct {
		Path  string `json:"path"`
		Code  string `json:"code"`
		Error string `json:"error"`
	} `json:"results"`
}

func (c cleanupReply) codes() []string {
	out := []string{}
	for _, r := range c.Results {
		out = append(out, r.Code)
	}
	return out
}

func threeOrphans() *fakeAgent {
	return &fakeAgent{enableAutoCleanup: true, orphans: []OrphanInfo{
		{Path: "/base/a", DirName: "a", CanDelete: true},
		{Path: "/base/b", DirName: "b", CanDelete: true},
		{Path: "/base/young", DirName: "young"},
	}}
}

// listed is a body for the listed route; fields is the JSON after the ID.
func listed(id, fields string) string { return `{"requestId":"` + id + `",` + fields + `}` }

func post(t *testing.T, srv *Server, url, body string) (int, cleanupReply) {
	t.Helper()
	w := httptest.NewRecorder()
	srv.routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, url, strings.NewReader(body)))
	var reply cleanupReply
	decodeJSON(t, w.Body, &reply)
	return w.Code, reply
}

func TestListedDeletesOnlyTheListed(t *testing.T) {
	agent := threeOrphans()
	code, reply := post(t, &Server{agent: agent}, listedURL, listed(testRunID, `"dryRun":false,"paths":["/base/b"]`))
	if code != http.StatusOK || !reflect.DeepEqual(agent.removedPaths, []string{"/base/b"}) {
		t.Fatalf("status %d, removed %v", code, agent.removedPaths)
	}
	if !reflect.DeepEqual(reply.codes(), []string{"deleted"}) || reply.Cleaned != 1 || reply.Orphaned != 3 ||
		reply.Eligible != 2 || reply.Skipped != 1 {
		t.Fatalf("reply %+v", reply)
	}
}

// Nothing outside the server's own scan is ever removed, whatever the string.
func TestListedNeverDeletesWhatIsNotAnEligibleOrphan(t *testing.T) {
	agent := threeOrphans()
	code, reply := post(t, &Server{agent: agent}, listedURL, listed(testRunID,
		`"dryRun":false,"paths":["/base/gone","/base/x/../a","/etc","/base","","/base/a/",null,"/base/young","/base/a","/base/a"]`))
	if code != http.StatusOK || !reflect.DeepEqual(agent.removedPaths, []string{"/base/a"}) {
		t.Fatalf("status %d, removed %v", code, agent.removedPaths)
	}
	// The null entry is "" again, and /base/a is listed twice.
	want := []string{"not_found", "not_found", "not_found", "not_found", "not_found", "not_found",
		"grace_period", "deleted"}
	if !reflect.DeepEqual(reply.codes(), want) || reply.Results[1].Path != "/base/x/../a" {
		t.Fatalf("results %+v", reply.Results)
	}
}

func TestListedEmptyListDeletesNothing(t *testing.T) {
	agent := threeOrphans()
	code, reply := post(t, &Server{agent: agent}, listedURL, listed(testRunID, `"dryRun":false,"paths":[]`))
	if code != http.StatusOK || len(agent.removedPaths) != 0 || reply.Cleaned != 0 || reply.Results == nil || len(reply.Results) != 0 {
		t.Fatalf("status %d, removed %v, reply %+v", code, agent.removedPaths, reply)
	}
}

// Listed deletion exists only on its own route: /cleanup ignores "paths" like
// any unknown field, as agents without the new route do.
func TestCleanupIgnoresPaths(t *testing.T) {
	for _, paths := range []string{`["/base/b"]`, `[]`, `null`, `1`} {
		agent := threeOrphans()
		code, reply := post(t, &Server{agent: agent}, "/api/orphans/cleanup", `{"dryRun":false,"paths":`+paths+`}`)
		if code != http.StatusOK || !reflect.DeepEqual(agent.removedPaths, []string{"/base/a", "/base/b"}) || reply.Results != nil {
			t.Fatalf("paths %s: status %d, removed %v, reply %+v", paths, code, agent.removedPaths, reply)
		}
	}
}

func TestCleanupEmptyObjectIsADryRun(t *testing.T) {
	agent := threeOrphans()
	code, reply := post(t, &Server{agent: agent}, "/api/orphans/cleanup", `{}`)
	if code != http.StatusOK || len(agent.removedPaths) != 0 || reply.Eligible != 2 || reply.Cleaned != 0 {
		t.Fatalf("status %d, removed %v, reply %+v", code, agent.removedPaths, reply)
	}
}

func TestListedRefusesBadBodies(t *testing.T) {
	huge := listed(testRunID, `"dryRun":false,"paths":["/base/a","`+strings.Repeat("x", 5<<20)+`"]`)
	ok := listed(testRunID, `"dryRun":false,"paths":["/base/a"]`)
	noID := `{"dryRun":false,"paths":["/base/a"]}`
	for _, tt := range []struct {
		name, body string
		status     int
	}{
		{"empty", "", 400},
		{"truncated", ok[:len(ok)-1], 400},
		{"trailing data", ok + "x", 400},
		{"number entry", listed(testRunID, `"dryRun":false,"paths":["/base/a",1]`), 400},
		{"object entry", listed(testRunID, `"dryRun":false,"paths":[{"path":"/base/a"}]`), 400},
		{"not a list", listed(testRunID, `"dryRun":false,"paths":"/base/a"`), 400},
		{"null list", listed(testRunID, `"dryRun":false,"paths":null`), 400},
		{"no list", listed(testRunID, `"dryRun":false`), 400},
		{"no ID", noID, 400},
		{"empty ID", listed("", `"dryRun":false,"paths":["/base/a"]`), 400},
		{"short ID", listed("abc", `"dryRun":false,"paths":["/base/a"]`), 400},
		{"long ID", listed(strings.Repeat("a", 65), `"dryRun":false,"paths":["/base/a"]`), 400},
		{"ID charset", listed("0123456789abcde/", `"dryRun":false,"paths":["/base/a"]`), 400},
		{"ID type", `{"requestId":1234567890123456,"dryRun":false,"paths":["/base/a"]}`, 400},
		{"oversized", huge, 413},
		{"oversized padding", ok + strings.Repeat(" ", 5<<20), 413},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := threeOrphans()
			code, reply := post(t, &Server{agent: agent}, listedURL, tt.body)
			if code != tt.status || reply.Error == "" || len(agent.removedPaths) != 0 {
				t.Fatalf("status %d (want %d), error %q, removed %v", code, tt.status, reply.Error, agent.removedPaths)
			}
		})
	}
}

func TestListedKeepsEveryGate(t *testing.T) {
	standby := false
	body := listed(testRunID, `"dryRun":false,"paths":["/base/a"]`)
	for _, tt := range []struct {
		name   string
		set    func(*fakeAgent)
		status int
	}{
		{"disabled", func(a *fakeAgent) { a.enableAutoCleanup = false }, 403},
		{"dry-run agent", func(a *fakeAgent) { a.cleanupDryRun = true }, 403},
		{"standby", func(a *fakeAgent) { a.haActive = &standby }, 409},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := threeOrphans()
			tt.set(agent)
			if code, _ := post(t, &Server{agent: agent}, listedURL, body); code != tt.status || len(agent.removedPaths) != 0 {
				t.Fatalf("status %d, removed %v", code, agent.removedPaths)
			}
		})
	}
	for _, tt := range []struct {
		name, method, token, origin string
		status                      int
	}{
		{"no token", http.MethodPost, "secret", "", 401},
		{"cross origin", http.MethodPost, "", "https://evil.example", 403},
		{"GET", http.MethodGet, "", "", 405},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := threeOrphans()
			r := httptest.NewRequest(tt.method, listedURL, strings.NewReader(body))
			if tt.origin != "" {
				r.Header.Set("Origin", tt.origin)
			}
			w := httptest.NewRecorder()
			(&Server{agent: agent, authToken: tt.token}).routes().ServeHTTP(w, r)
			if w.Code != tt.status || len(agent.removedPaths) != 0 {
				t.Fatalf("status %d, removed %v", w.Code, agent.removedPaths)
			}
		})
	}
	// dryRun defaults to true: listing paths alone removes nothing.
	agent := threeOrphans()
	code, reply := post(t, &Server{agent: agent}, listedURL, listed(testRunID, `"paths":["/base/a"]`))
	if code != http.StatusOK || len(agent.removedPaths) != 0 || !reflect.DeepEqual(reply.codes(), []string{"would_delete"}) {
		t.Fatalf("status %d, removed %v, reply %+v", code, agent.removedPaths, reply)
	}
}

// A repeated requestId is answered with the first result: one deletion, one
// audit record per path, even if the agent's gates have closed since.
func TestListedRepeatReturnsTheOriginalResult(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "audit.log")
	logger, err := audit.NewLogger(audit.Config{Enabled: true, FilePath: logPath, MaxFileSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logger.Close() }()
	agent := threeOrphans()
	agent.logger = logger
	srv := &Server{agent: agent}
	body := listed(testRunID, `"dryRun":false,"paths":["/base/a","/base/b"]`)

	code, first := post(t, srv, listedURL, body)
	agent.orphans, agent.enableAutoCleanup = nil, false
	again, second := post(t, srv, listedURL, body)

	if code != http.StatusOK || again != http.StatusOK || !reflect.DeepEqual(first, second) ||
		!reflect.DeepEqual(second.codes(), []string{"deleted", "deleted"}) {
		t.Fatalf("first %d %+v, repeat %d %+v", code, first, again, second)
	}
	if !reflect.DeepEqual(agent.removedPaths, []string{"/base/a", "/base/b"}) {
		t.Fatalf("removed %v", agent.removedPaths)
	}
	entries, _, err := audit.QueryLog(logPath, audit.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, e := range entries {
		if e.Action == audit.ActionCleanup && e.Success {
			got[e.Path]++
		}
	}
	if !reflect.DeepEqual(got, map[string]int{"/base/a": 1, "/base/b": 1}) {
		t.Fatalf("audit entries %v", got)
	}
}

// gatedAgent holds the scan until released.
type gatedAgent struct {
	*fakeAgent
	scans   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (g *gatedAgent) ListOrphans(ctx context.Context) ([]OrphanInfo, error) {
	if g.scans.Add(1) == 1 {
		close(g.entered)
	}
	<-g.release
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return g.fakeAgent.ListOrphans(ctx)
}

// The first request's client goes away (as when a connection drops); the run
// still completes, and the repeat that arrives during it waits for its result.
func TestListedConcurrentRepeatWaitsForTheSameResult(t *testing.T) {
	agent := &gatedAgent{fakeAgent: threeOrphans(), entered: make(chan struct{}), release: make(chan struct{})}
	srv := &Server{agent: agent}
	body := listed(testRunID, `"dryRun":false,"paths":["/base/a"]`)
	ctx, cancel := context.WithCancel(context.Background())

	recorders := []*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
	var wg sync.WaitGroup
	serve := func(i int, ctx context.Context) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, listedURL, strings.NewReader(body))
			srv.routes().ServeHTTP(recorders[i], r)
		}()
	}
	serve(0, ctx)
	<-agent.entered
	cancel()
	serve(1, context.Background())
	time.Sleep(50 * time.Millisecond)
	close(agent.release)
	wg.Wait()

	var reply cleanupReply
	decodeJSON(t, recorders[1].Body, &reply)
	if agent.scans.Load() != 1 || !reflect.DeepEqual(agent.removedPaths, []string{"/base/a"}) {
		t.Fatalf("scans %d, removed %v", agent.scans.Load(), agent.removedPaths)
	}
	if recorders[1].Code != http.StatusOK || !reflect.DeepEqual(reply.codes(), []string{"deleted"}) {
		t.Fatalf("repeat: %d %+v", recorders[1].Code, reply)
	}
}

func TestListedRecordIsBoundedAndExpires(t *testing.T) {
	agent := threeOrphans()
	now := time.Unix(1000, 0)
	srv := &Server{agent: agent, now: func() time.Time { return now }}
	run := func(id string) string {
		_, reply := post(t, srv, listedURL, listed(id, `"paths":["/base/a"]`))
		return strings.Join(reply.codes(), ",")
	}
	// The fake's orphan list shows whether a request ran again.
	forget := func() { agent.orphans = nil }

	for i := range cleanupRunsMax + 1 {
		run("run-000000000000-" + strconv.Itoa(i))
	}
	if len(srv.cleanupRuns.byID) != cleanupRunsMax {
		t.Fatalf("%d runs recorded", len(srv.cleanupRuns.byID))
	}
	forget()
	if got := run("run-000000000000-1"); got != "would_delete" {
		t.Fatalf("recorded run answered %q", got)
	}
	if got := run("run-000000000000-0"); got != "not_found" {
		t.Fatalf("evicted oldest run answered %q", got)
	}
	now = now.Add(cleanupRunTTL)
	if got := run("run-000000000000-9"); got != "not_found" {
		t.Fatalf("expired run answered %q", got)
	}
}

func TestListedRecordIsBoundedInBytes(t *testing.T) {
	var runs cleanupRuns
	now := time.Unix(1000, 0)
	for i := range 5 {
		run, _ := runs.get(strconv.Itoa(i), [32]byte{}, now, true)
		runs.finish(run, 200, make([]byte, cleanupRunsMaxSize/2), nil, now)
	}
	if len(runs.byID) != 2 || runs.size > cleanupRunsMaxSize {
		t.Fatalf("%d runs, %d bytes", len(runs.byID), runs.size)
	}
	// Of an answer above the limit only the compact form is kept.
	run, _ := runs.get("big", [32]byte{}, now, true)
	runs.finish(run, 500, make([]byte, cleanupRunsMaxSize+1), []byte("compact"), now)
	got, _ := runs.get("big", [32]byte{}, now, false)
	if got == nil || got.status != 200 || string(got.body) != "compact" || runs.size > cleanupRunsMaxSize {
		t.Fatalf("record %+v, %d bytes", got, runs.size)
	}
}

func TestListedReportsFailures(t *testing.T) {
	agent := threeOrphans()
	agent.removeErr = errors.New("device busy")
	_, reply := post(t, &Server{agent: agent}, listedURL, listed(testRunID, `"dryRun":false,"paths":["/base/a"]`))
	if !reflect.DeepEqual(reply.codes(), []string{"failed"}) || reply.Results[0].Error != "device busy" || reply.Cleaned != 0 {
		t.Fatalf("reply %+v", reply)
	}
}

func TestListedScanFailureIsARequestError(t *testing.T) {
	agent := threeOrphans()
	agent.listErr = errors.New("list PVs: boom")
	code, reply := post(t, &Server{agent: agent}, listedURL, listed(testRunID, `"dryRun":false,"paths":["/base/a"]`))
	if code != http.StatusInternalServerError || reply.Code != "scan_failed" || !strings.Contains(reply.Error, "boom") ||
		reply.Results != nil || len(agent.removedPaths) != 0 {
		t.Fatalf("status %d, reply %+v, removed %v", code, reply, agent.removedPaths)
	}
}

func TestOrphanListFailureIsAnError(t *testing.T) {
	agent := threeOrphans()
	agent.listErr = errors.New("list PVs: boom")
	w := httptest.NewRecorder()
	(&Server{agent: agent, client: fake.NewSimpleClientset()}).routes().
		ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/orphans", nil))
	var reply map[string]interface{}
	decodeJSON(t, w.Body, &reply)
	if w.Code != http.StatusInternalServerError || reply["error"] != "list PVs: boom" || reply["orphans"] != nil {
		t.Fatalf("status %d, reply %v", w.Code, reply)
	}
}

// An agent without the route has only "/" to match it, which serves the page:
// the dashboard relies on this to tell that nothing was deleted.
func TestAgentWithoutTheListedRouteAnswersWithThePage(t *testing.T) {
	agent := threeOrphans()
	srv := &Server{agent: agent}
	old := http.NewServeMux()
	old.HandleFunc("/", srv.handleIndex)
	old.HandleFunc("/api/orphans/delete", srv.handleAPIOrphansDelete)
	old.HandleFunc("/api/orphans/cleanup", srv.handleAPIOrphansCleanup)
	w := httptest.NewRecorder()
	old.ServeHTTP(w, httptest.NewRequest(http.MethodPost, listedURL,
		strings.NewReader(listed(testRunID, `"dryRun":false,"paths":["/base/a"]`))))
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") || len(agent.removedPaths) != 0 {
		t.Fatalf("status %d, type %q, removed %v", w.Code, w.Header().Get("Content-Type"), agent.removedPaths)
	}
}

type slowAgent struct{ *fakeAgent }

func (s slowAgent) ListOrphans(ctx context.Context) ([]OrphanInfo, error) {
	time.Sleep(300 * time.Millisecond)
	return s.fakeAgent.ListOrphans(ctx)
}

// A large list can take longer than the server's write timeout; the answer
// must still arrive.
func TestListedOutlivesTheWriteTimeout(t *testing.T) {
	ts := httptest.NewUnstartedServer((&Server{agent: slowAgent{threeOrphans()}}).routes())
	ts.Config.WriteTimeout = 100 * time.Millisecond
	ts.Start()
	defer ts.Close()
	resp, err := http.Post(ts.URL+listedURL, "application/json",
		strings.NewReader(listed(testRunID, `"dryRun":false,"paths":["/base/a"]`)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// Two requests can both find no record and then claim; only one may run.
func TestListedClaimIsExclusive(t *testing.T) {
	var runs cleanupRuns
	var firsts atomic.Int32
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, first := runs.get(testRunID, [32]byte{}, time.Unix(1000, 0), true); first {
				firsts.Add(1)
			}
		}()
	}
	wg.Wait()
	if firsts.Load() != 1 {
		t.Fatalf("%d callers were told to run", firsts.Load())
	}
}
