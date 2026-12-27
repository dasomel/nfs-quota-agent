package ui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
)

func TestListedRefusesAReusedIDWithDifferentContent(t *testing.T) {
	agent := threeOrphans()
	srv := &Server{agent: agent}
	body := listed(testRunID, `"dryRun":false,"paths":["/base/a","/base/gone"]`)
	if code, _ := post(t, srv, listedURL, body); code != http.StatusOK {
		t.Fatalf("first: %d", code)
	}
	for name, fields := range map[string]string{
		"other path":  `"dryRun":false,"paths":["/base/b"]`,
		"order":       `"dryRun":false,"paths":["/base/gone","/base/a"]`,
		"dry run":     `"paths":["/base/a","/base/gone"]`,
		"split paths": `"dryRun":false,"paths":["/base/a/base/gone"]`,
	} {
		code, reply := post(t, srv, listedURL, listed(testRunID, fields))
		if code != http.StatusUnprocessableEntity || reply.Code != "request_id_reused" || reply.Error == "" || reply.Results != nil {
			t.Errorf("%s: %d %+v", name, code, reply)
		}
	}
	// The record is as it was, and nothing more was removed.
	code, reply := post(t, srv, listedURL, body)
	if code != http.StatusOK || !reflect.DeepEqual(reply.codes(), []string{"deleted", "not_found"}) ||
		!reflect.DeepEqual(agent.removedPaths, []string{"/base/a"}) {
		t.Fatalf("repeat: %d %+v, removed %v", code, reply, agent.removedPaths)
	}
}

// serveListed runs one request in the background; the channel gets its recorder.
func serveListed(ctx context.Context, srv *Server, body io.Reader) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		srv.routes().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, listedURL, body))
		done <- w
	}()
	return done
}

func gatedRun(body string) (*gatedAgent, *Server, <-chan *httptest.ResponseRecorder) {
	agent := &gatedAgent{fakeAgent: threeOrphans(), entered: make(chan struct{}), release: make(chan struct{})}
	srv := &Server{agent: agent}
	first := serveListed(context.Background(), srv, strings.NewReader(body))
	<-agent.entered
	return agent, srv, first
}

func TestListedCapsTheRequestsWaitingOnARun(t *testing.T) {
	body := listed(testRunID, `"dryRun":false,"paths":["/base/a"]`)
	agent, srv, first := gatedRun(body)
	var waiting []<-chan *httptest.ResponseRecorder
	for range 4 {
		waiting = append(waiting, serveListed(context.Background(), srv, strings.NewReader(body)))
		time.Sleep(50 * time.Millisecond)
	}
	var over *httptest.ResponseRecorder
	select {
	case over = <-serveListed(context.Background(), srv, strings.NewReader(body)):
	case <-time.After(2 * time.Second):
	}
	close(agent.release)
	for _, done := range append(waiting, first) {
		if w := <-done; w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"deleted"`) {
			t.Errorf("waiter: %d %s", w.Code, w.Body)
		}
	}
	if over == nil || over.Code != http.StatusTooManyRequests || !strings.Contains(over.Body.String(), "run_in_progress") {
		t.Fatalf("over the cap: %+v", over)
	}
	// Those that left no longer count.
	if code, _ := post(t, srv, listedURL, body); code != http.StatusOK || len(agent.removedPaths) != 1 {
		t.Fatalf("status %d, removed %v", code, agent.removedPaths)
	}
}

func TestListedWaiterThatLeavesMakesRoom(t *testing.T) {
	body := listed(testRunID, `"dryRun":false,"paths":["/base/a"]`)
	agent, srv, first := gatedRun(body)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waiting []<-chan *httptest.ResponseRecorder
	for range cleanupRunWaitersMax {
		waiting = append(waiting, serveListed(ctx, srv, strings.NewReader(body)))
		time.Sleep(50 * time.Millisecond)
	}
	// The places are taken, so those above are waiting.
	if w := <-serveListed(context.Background(), srv, strings.NewReader(body)); w.Code != http.StatusTooManyRequests {
		t.Errorf("over the cap: %d %s", w.Code, w.Body)
	}
	cancel() // they disconnect while the run is still going
	for _, done := range waiting {
		<-done
	}
	later := serveListed(context.Background(), srv, strings.NewReader(body))
	select {
	case w := <-later:
		close(agent.release)
		<-first
		t.Fatalf("not admitted after the waiters left: %d %s", w.Code, w.Body)
	case <-time.After(200 * time.Millisecond):
	}
	close(agent.release)
	<-first
	if w := <-later; w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"deleted"`) {
		t.Fatalf("later waiter: %d %s", w.Code, w.Body)
	}
}

// The decoder would turn the bad byte into U+FFFD, which may name a sibling.
func TestListedRefusesABodyThatIsNotUTF8(t *testing.T) {
	agent := threeOrphans()
	agent.orphans = []OrphanInfo{{Path: "/base/b\ufffd", DirName: "b\ufffd", CanDelete: true}}
	srv := &Server{agent: agent}
	code, reply := post(t, srv, listedURL, listed(testRunID, "\"dryRun\":false,\"paths\":[\"/base/b\xff\"]"))
	if code != http.StatusBadRequest || reply.Error == "" || reply.Results != nil || len(agent.removedPaths) != 0 {
		t.Fatalf("%d %+v, removed %q", code, reply, agent.removedPaths)
	}
	code, _ = post(t, srv, "/api/orphans/delete", "{\"path\":\"/base/b\xff\"}")
	if code != http.StatusBadRequest || len(agent.removedPaths) != 0 {
		t.Fatalf("per path: %d, removed %q", code, agent.removedPaths)
	}
}

// heldFromReading is the live heap that was allocated while a listed request was
// handled: what a request still keeps of its body, wherever in the handler it
// was read or decoded. Other allocations in the test binary do not count. It
// needs runtime.MemProfileRate = 1.
func heldFromReading() (held int64) {
	read := runtime.FuncForPC(reflect.ValueOf((*Server).handleAPIOrphansDeleteListed).Pointer()).Name()
	// The profile is as of the last collection; more of them also empty the pools.
	runtime.GC()
	runtime.GC()
	runtime.GC()
	var records []runtime.MemProfileRecord
	n, ok := runtime.MemProfile(nil, false)
	for !ok {
		records = make([]runtime.MemProfileRecord, n+100)
		n, ok = runtime.MemProfile(records, false)
	}
	for _, record := range records[:n] {
		frames := runtime.CallersFrames(record.Stack())
		for {
			frame, more := frames.Next()
			if frame.Function == read {
				held += record.InUseBytes()
				break
			}
			if !more {
				break
			}
		}
	}
	return held
}

// awaitWaiters returns once n repeats are waiting for the run testRunID.
func awaitWaiters(t *testing.T, srv *Server, n int) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		srv.cleanupRuns.mu.Lock()
		waiters := srv.cleanupRuns.byID[testRunID].waiters
		srv.cleanupRuns.mu.Unlock()
		if waiters == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests waiting, want %d", waiters, n)
		}
	}
}

func TestListedWaiterKeepsNoBody(t *testing.T) {
	rate := runtime.MemProfileRate
	runtime.MemProfileRate = 1 // every allocation from here on is in the profile
	t.Cleanup(func() { runtime.MemProfileRate = rate })
	path := `"/base/` + strings.Repeat("x", 4000) + `"`
	body := listed(testRunID, `"dryRun":false,"paths":[`+path+strings.Repeat(","+path, 999)+`]`)
	agent, srv, first := gatedRun(body)
	// The running request holds its 4 MB list, so the profile does see one.
	before := heldFromReading()
	var waiting []<-chan *httptest.ResponseRecorder
	for i := range cleanupRunWaitersMax {
		waiting = append(waiting, serveListed(context.Background(), srv, strings.NewReader(body)))
		awaitWaiters(t, srv, i+1)
	}
	grown := heldFromReading() - before
	close(agent.release)
	for _, done := range append(waiting, first) {
		<-done
	}
	if before < 3<<20 {
		t.Fatalf("the running request's list is not in the profile: %d bytes", before)
	}
	// Each retained path list would be about 4 MB.
	if grown > 1<<20 {
		t.Fatalf("%d waiters keep %d bytes", cleanupRunWaitersMax, grown)
	}
}

func TestListedBoundsConcurrentDecoding(t *testing.T) {
	agent := threeOrphans()
	srv := &Server{agent: agent}
	body := func(id string) string { return listed(id, `"paths":["/base/a"]`) }
	var held []<-chan *httptest.ResponseRecorder
	var pipes []*io.PipeWriter
	for _, id := range []string{"run-held-00000000-1", "run-held-00000000-2"} {
		pr, pw := io.Pipe()
		held = append(held, serveListed(context.Background(), srv, pr))
		if _, err := pw.Write([]byte(body(id)[:1])); err != nil { // returns once it is being read
			t.Fatal(err)
		}
		pipes = append(pipes, pw)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	over := <-serveListed(ctx, srv, strings.NewReader(body(testRunID)))
	var wg sync.WaitGroup
	for i, pw := range pipes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = pw.Write([]byte(body("run-held-00000000-" + string(rune('1'+i)))[1:]))
			_ = pw.Close()
		}()
	}
	for _, done := range held {
		if w := <-done; w.Code != http.StatusOK {
			t.Errorf("held: %d %s", w.Code, w.Body)
		}
	}
	wg.Wait()
	if over.Code != http.StatusTooManyRequests || !strings.Contains(over.Body.String(), "too_many_requests") {
		t.Fatalf("third decode: %d %s", over.Code, over.Body)
	}
	if code, _ := post(t, srv, listedURL, body(testRunID)); code != http.StatusOK {
		t.Fatalf("after release: %d", code)
	}
}

// A recorded answer is read only by who could run the deletion.
func TestListedReplayIsBehindAuthAndOriginChecks(t *testing.T) {
	agent := threeOrphans()
	srv := &Server{agent: agent, authToken: "secret"}
	body := listed(testRunID, `"dryRun":false,"paths":["/base/a"]`)
	send := func(token, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, listedURL, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		srv.routes().ServeHTTP(w, r)
		return w
	}
	if w := send("secret", ""); w.Code != http.StatusOK {
		t.Fatalf("run: %d %s", w.Code, w.Body)
	}
	for _, tt := range []struct {
		name, token, origin string
		status              int
	}{
		{"no token", "", "", 401},
		{"wrong token", "guess", "", 401},
		{"cross origin", "secret", "https://evil.example", 403},
	} {
		w := send(tt.token, tt.origin)
		if w.Code != tt.status || strings.Contains(w.Body.String(), "deleted") || strings.Contains(w.Body.String(), "/base/a") {
			t.Errorf("%s: %d %s", tt.name, w.Code, w.Body)
		}
	}
}

// A lone surrogate escape is valid UTF-8 on the wire and decodes to U+FFFD, as
// does a bad byte, so a decoded U+FFFD may stand for a different name.
func TestDeletionRefusesAPathWithTheReplacementCharacter(t *testing.T) {
	for _, url := range []string{listedURL, "/api/orphans/delete"} {
		for _, tt := range []struct{ name, path string }{
			{"lone surrogate", `/base/b\udcff`},
			{"literal", "/base/b\ufffd"},
			{"escaped", `/base/b\ufffd`},
		} {
			t.Run(url+" "+tt.name, func(t *testing.T) {
				agent := threeOrphans()
				agent.orphans = append(agent.orphans, OrphanInfo{Path: "/base/b\ufffd", DirName: "b\ufffd", CanDelete: true})
				body := `{"path":"` + tt.path + `"}`
				if url == listedURL {
					// An eligible path beside it: the whole request is refused.
					body = listed(testRunID, `"dryRun":false,"paths":["/base/a","`+tt.path+`"]`)
				}
				code, reply := post(t, &Server{agent: agent}, url, body)
				if code != http.StatusBadRequest || !strings.Contains(reply.Error, "U+FFFD") || reply.Results != nil ||
					len(agent.removedPaths) != 0 {
					t.Fatalf("%d %+v, removed %q", code, reply, agent.removedPaths)
				}
			})
		}
	}
}

// JSON cannot carry such a path back, so the list says the row cannot be named.
func TestOrphanListMarksPathsThatJSONCannotName(t *testing.T) {
	agent := threeOrphans()
	agent.orphans = []OrphanInfo{
		{Path: "/base/bad\xff", DirName: "bad\xff", CanDelete: true},
		{Path: "/base/b\ufffd", DirName: "b\ufffd", CanDelete: true},
		{Path: "/base/ok", DirName: "ok", CanDelete: true},
	}
	w := httptest.NewRecorder()
	(&Server{agent: agent, client: fake.NewSimpleClientset()}).routes().
		ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/orphans", nil))
	var reply struct {
		Orphans []map[string]interface{} `json:"orphans"`
	}
	decodeJSON(t, w.Body, &reply)
	if len(reply.Orphans) != 3 || reply.Orphans[0]["invalidName"] != true || reply.Orphans[1]["invalidName"] != true ||
		reply.Orphans[2]["invalidName"] != nil {
		t.Fatalf("orphans %v", reply.Orphans)
	}
}
