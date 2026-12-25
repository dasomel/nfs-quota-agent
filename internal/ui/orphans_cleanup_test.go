package ui

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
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

func postCleanup(t *testing.T, srv *Server, body string) (int, cleanupReply) {
	t.Helper()
	w := httptest.NewRecorder()
	srv.routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/orphans/cleanup", strings.NewReader(body)))
	var reply cleanupReply
	decodeJSON(t, w.Body, &reply)
	return w.Code, reply
}

func TestCleanupPathsDeletesOnlyTheListed(t *testing.T) {
	agent := threeOrphans()
	code, reply := postCleanup(t, &Server{agent: agent}, `{"dryRun":false,"paths":["/base/b"]}`)
	if code != http.StatusOK || !reflect.DeepEqual(agent.removedPaths, []string{"/base/b"}) {
		t.Fatalf("status %d, removed %v", code, agent.removedPaths)
	}
	if !reflect.DeepEqual(reply.codes(), []string{"deleted"}) || reply.Cleaned != 1 || reply.Orphaned != 3 ||
		reply.Eligible != 2 || reply.Skipped != 1 {
		t.Fatalf("reply %+v", reply)
	}
}

// Nothing outside the server's own scan is ever removed, whatever the string.
func TestCleanupPathsNeverDeletesWhatIsNotAnEligibleOrphan(t *testing.T) {
	agent := threeOrphans()
	code, reply := postCleanup(t, &Server{agent: agent},
		`{"dryRun":false,"paths":["/base/gone","/base/x/../a","/etc","/base","","/base/a/",null,"/base/young","/base/a","/base/a"]}`)
	if code != http.StatusOK || !reflect.DeepEqual(agent.removedPaths, []string{"/base/a"}) {
		t.Fatalf("status %d, removed %v", code, agent.removedPaths)
	}
	want := []string{"not_found", "not_found", "not_found", "not_found", "not_found", "not_found", "duplicate",
		"grace_period", "deleted", "duplicate"}
	if !reflect.DeepEqual(reply.codes(), want) || reply.Results[1].Path != "/base/x/../a" {
		t.Fatalf("results %+v", reply.Results)
	}
}

func TestCleanupPathsEmptyListDeletesNothing(t *testing.T) {
	agent := threeOrphans()
	code, reply := postCleanup(t, &Server{agent: agent}, `{"dryRun":false,"paths":[]}`)
	if code != http.StatusOK || len(agent.removedPaths) != 0 || reply.Cleaned != 0 || reply.Results == nil || len(reply.Results) != 0 {
		t.Fatalf("status %d, removed %v, reply %+v", code, agent.removedPaths, reply)
	}
}

func TestCleanupWithoutPathsIsUnchanged(t *testing.T) {
	agent := threeOrphans()
	code, reply := postCleanup(t, &Server{agent: agent}, `{"dryRun":false}`)
	if code != http.StatusOK || !reflect.DeepEqual(agent.removedPaths, []string{"/base/a", "/base/b"}) || reply.Results != nil {
		t.Fatalf("status %d, removed %v, reply %+v", code, agent.removedPaths, reply)
	}
	agent = threeOrphans()
	if code, _ := postCleanup(t, &Server{agent: agent}, ""); code != http.StatusBadRequest || len(agent.removedPaths) != 0 {
		t.Fatalf("empty body: status %d, removed %v", code, agent.removedPaths)
	}
}

func TestCleanupPathsRefusesBadBodies(t *testing.T) {
	huge := `{"dryRun":false,"paths":["/base/a","` + strings.Repeat("x", 5<<20) + `"]}`
	for _, tt := range []struct {
		name, body string
		status     int
	}{
		{"truncated", `{"dryRun":false,"paths":["/base/a"]`, 400},
		{"trailing data", `{"dryRun":false,"paths":["/base/a"]}x`, 400},
		{"number entry", `{"dryRun":false,"paths":["/base/a",1]}`, 400},
		{"object entry", `{"dryRun":false,"paths":[{"path":"/base/a"}]}`, 400},
		{"not a list", `{"dryRun":false,"paths":"/base/a"}`, 400},
		{"null list", `{"dryRun":false,"paths":null}`, 400},
		{"oversized", huge, 413},
		{"oversized padding", `{"dryRun":false,"paths":["/base/a"]}` + strings.Repeat(" ", 5<<20), 413},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := threeOrphans()
			code, reply := postCleanup(t, &Server{agent: agent}, tt.body)
			if code != tt.status || reply.Error == "" || len(agent.removedPaths) != 0 {
				t.Fatalf("status %d (want %d), error %q, removed %v", code, tt.status, reply.Error, agent.removedPaths)
			}
		})
	}
}

func TestCleanupPathsKeepsEveryGate(t *testing.T) {
	standby := false
	const body = `{"dryRun":false,"paths":["/base/a"]}`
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
			if code, _ := postCleanup(t, &Server{agent: agent}, body); code != tt.status || len(agent.removedPaths) != 0 {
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
			r := httptest.NewRequest(tt.method, "/api/orphans/cleanup", strings.NewReader(body))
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
	code, reply := postCleanup(t, &Server{agent: agent}, `{"paths":["/base/a"]}`)
	if code != http.StatusOK || len(agent.removedPaths) != 0 || !reflect.DeepEqual(reply.codes(), []string{"would_delete"}) {
		t.Fatalf("status %d, removed %v, reply %+v", code, agent.removedPaths, reply)
	}
}

func TestCleanupPathsAuditsEachDeletionAndReportsFailures(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "audit.log")
	logger, err := audit.NewLogger(audit.Config{Enabled: true, FilePath: logPath, MaxFileSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logger.Close() }()
	agent := threeOrphans()
	agent.logger = logger
	postCleanup(t, &Server{agent: agent}, `{"dryRun":false,"paths":["/base/a","/base/b"]}`)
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

	agent = threeOrphans()
	agent.removeErr = errors.New("device busy")
	_, reply := postCleanup(t, &Server{agent: agent}, `{"dryRun":false,"paths":["/base/a"]}`)
	if !reflect.DeepEqual(reply.codes(), []string{"failed"}) || reply.Results[0].Error != "device busy" || reply.Cleaned != 0 {
		t.Fatalf("reply %+v", reply)
	}
}

func TestCleanupPathsScanFailureIsARequestError(t *testing.T) {
	agent := threeOrphans()
	agent.listErr = errors.New("list PVs: boom")
	code, reply := postCleanup(t, &Server{agent: agent}, `{"dryRun":false,"paths":["/base/a"]}`)
	if code != http.StatusInternalServerError || reply.Code != "scan_failed" || !strings.Contains(reply.Error, "boom") ||
		reply.Results != nil || len(agent.removedPaths) != 0 {
		t.Fatalf("status %d, reply %+v, removed %v", code, reply, agent.removedPaths)
	}
}

type slowAgent struct{ *fakeAgent }

func (s slowAgent) ListOrphans(ctx context.Context) ([]OrphanInfo, error) {
	time.Sleep(300 * time.Millisecond)
	return s.fakeAgent.ListOrphans(ctx)
}

// A large list can take longer than the server's write timeout; the answer
// must still arrive.
func TestCleanupPathsOutlivesTheWriteTimeout(t *testing.T) {
	ts := httptest.NewUnstartedServer((&Server{agent: slowAgent{threeOrphans()}}).routes())
	ts.Config.WriteTimeout = 100 * time.Millisecond
	ts.Start()
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/api/orphans/cleanup", "application/json", strings.NewReader(`{"dryRun":false,"paths":["/base/a"]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
