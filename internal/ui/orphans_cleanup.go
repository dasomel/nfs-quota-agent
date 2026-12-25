/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ui

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Limits of a listed deletion.
//
// D34: one request names at most maxListedPaths paths of at most
// maxListedPathLen (PATH_MAX) bytes, in at most maxListedBody bytes, so the rows,
// audit records and memory of one run are bounded. Cost: a longer list is refused
// whole; the body bound is the tighter one for very long paths (an average above
// about 400 bytes at the full count). Escape hatch: /api/orphans/cleanup removes
// everything eligible without a list.
const (
	maxListedBody      = 4 << 20
	maxListedPaths     = 10000
	maxListedPathLen   = 4096
	listedWriteTimeout = 10 * time.Minute

	cleanupRunTTL      = 5 * time.Minute
	cleanupRunsMax     = 32
	cleanupRunsMaxSize = 16 << 20
)

// D36: the memory of requests that are not running is bounded too. At most
// cleanupDecodeMax bodies are read and decoded at once; a further one waits,
// with its body unread, for cleanupDecodeWait and is then refused. At most
// cleanupRunWaitersMax repeats wait on a running one, holding its ID and digest
// only. Cost: with slow uploads an honest request can be refused (the server's
// read timeout bounds how long a slot is held). The waiter refusal has its own
// code, run_in_progress, because that run may well be deleting. Escape hatch:
// repeat the request; raise the constants with the container's memory limit.
const (
	cleanupDecodeMax     = 2
	cleanupDecodeWait    = 5 * time.Second
	cleanupRunWaitersMax = 4
)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

// D33: listed deletion is idempotent per requestId. A browser re-sends a POST by
// itself when the connection drops before the answer; without this the second
// request reports not_found for everything the first one deleted. A repeat gets
// the first run's answer, waiting for it if it is still running. Cost: up to
// cleanupRunsMax runs, in progress ones included, and cleanupRunsMaxSize bytes
// of finished answers stay in memory for cleanupRunTTL; a new ID is refused
// while cleanupRunsMax runs are in progress, and a repeat of an answer above the
// size bound gets only its counts. The record is per process:
// after a restart, on another replica, or once evicted, a repeat runs again and
// answers not_found for what is already gone. A repeat whose paths, their order
// or dry run differ from the first is refused, by digest. An ID reveals nothing new: reading a record needs the same
// authentication as running the deletion and listing the orphans. Escape hatch:
// send a new requestId to force a new run.
type cleanupRuns struct {
	mu       sync.Mutex
	byID     map[string]*cleanupRun
	finished []*cleanupRun // oldest first; running ones are never evicted
	size     int
}

type cleanupRun struct {
	id      string
	digest  [sha256.Size]byte // of the request that claimed it
	waiters int               // repeats waiting for done
	done    chan struct{}     // closed once status and body are set
	status  int
	body    []byte
	at      time.Time // when it finished
}

// get returns the run recorded for id. With claim, it records a new one if there
// is none, and first reports that the caller has to perform it; run is nil if
// there is no room for another run in progress.
func (c *cleanupRuns) get(id string, digest [sha256.Size]byte, now time.Time, claim bool) (run *cleanupRun, first bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evict(now)
	if run = c.byID[id]; run != nil || !claim {
		return run, false
	}
	if len(c.byID)-len(c.finished) >= cleanupRunsMax {
		return nil, false
	}
	if c.byID == nil {
		c.byID = make(map[string]*cleanupRun)
	}
	run = &cleanupRun{id: id, digest: digest, done: make(chan struct{})}
	c.byID[id] = run
	c.evict(now) // the oldest finished answer makes room
	return run, true
}

// addWaiter counts one more repeat waiting for run, unless there are too many.
func (c *cleanupRuns) addWaiter(run *cleanupRun) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if run.waiters >= cleanupRunWaitersMax {
		return false
	}
	run.waiters++
	return true
}

func (c *cleanupRuns) removeWaiter(run *cleanupRun) {
	c.mu.Lock()
	defer c.mu.Unlock()
	run.waiters--
}

// finish records the answer of run; compact is kept instead of a body above the
// size bound.
func (c *cleanupRuns) finish(run *cleanupRun, status int, body, compact []byte, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(body) > cleanupRunsMaxSize {
		status, body = http.StatusOK, compact
	}
	run.status, run.body, run.at = status, body, now
	c.finished = append(c.finished, run)
	c.size += len(body)
	close(run.done)
	c.evict(now)
}

func (c *cleanupRuns) evict(now time.Time) {
	for len(c.finished) > 0 {
		oldest := c.finished[0]
		if now.Sub(oldest.at) < cleanupRunTTL && len(c.byID) <= cleanupRunsMax &&
			c.size <= cleanupRunsMaxSize {
			return
		}
		c.finished[0] = nil
		c.finished = c.finished[1:]
		c.size -= len(oldest.body)
		delete(c.byID, oldest.id)
	}
}

// orphanResult says what happened to one requested path. Code is one of
// "deleted", "would_delete" (dryRun), "not_found", "grace_period" or "failed";
// Error is set for "failed". Only "failed" may have removed part of the
// directory.
type orphanResult struct {
	Path  string `json:"path"`
	Code  string `json:"code"`
	Error string `json:"error,omitempty"`
}

// D38: Go's JSON coding turns both bytes that are not UTF-8 and lone surrogate
// escapes into U+FFFD, so a path holding it cannot be told from a sibling's.
// ContainsRune also matches bytes that are not UTF-8, as the list needs. Cost:
// a directory really named with U+FFFD is removed on the host, or by the
// automatic cleanup. Escape hatch: none over this API.
func unnameablePath(path string) bool { return strings.ContainsRune(path, utf8.RuneError) }

const unnameablePathError = "a path contains the replacement character U+FFFD, which cannot identify a directory " +
	"unambiguously; nothing was deleted, remove that directory on the host"

// handleAPIOrphansDeleteListed removes only the named orphans.
//
// D3: this is its own route, not a field of /api/orphans/cleanup, because an
// older agent ignores unknown fields there and removes every eligible orphan.
// An older agent answers this route with the dashboard page, removing nothing.
// Cost: a second cleanup route. Escape hatch: /api/orphans/cleanup still removes
// everything eligible.
func (ui *Server) handleAPIOrphansDeleteListed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if ui.agent == nil {
		writeError(w, http.StatusBadRequest, "agent not available")
		return
	}

	// D32: removing a long list can outlast the server's write timeout, which
	// would delete and then answer nothing. Cost: a stuck filesystem holds this
	// connection for up to listedWriteTimeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(listedWriteTimeout))

	req, ok := ui.readListedRequest(w, r)
	if !ok {
		return
	}
	paths, dryRun, digest := req.paths, req.dryRun, req.digest()

	// Looked up before the checks below: they can change after the first run,
	// and a repeat of it must not be told that nothing was deleted.
	if run, _ := ui.cleanupRuns.get(req.id, digest, ui.clock(), false); run != nil {
		if run.digest != digest {
			refuseReusedID(w)
			return
		}
		// req and paths are not used past here, so a waiter keeps no body.
		ui.answerRun(w, r, run)
		return
	}

	// The same gates as a real /api/orphans/cleanup.
	if !dryRun {
		if !ui.agent.EnableAutoCleanup() {
			writeError(w, http.StatusForbidden, "cleanup is not enabled")
			return
		}
		if ui.agent.CleanupDryRun() {
			writeError(w, http.StatusForbidden, "deletion not allowed in dry-run mode")
			return
		}
		if !ui.agent.HAActive() {
			writeError(w, http.StatusConflict, "this instance is HA standby; quota mutation refused")
			return
		}
	}

	run, first := ui.cleanupRuns.get(req.id, digest, ui.clock(), true)
	switch {
	case run == nil:
		refuseBusy(w, "too_many_runs", "too many deletion runs are in progress; try again later")
	case run.digest != digest:
		refuseReusedID(w)
	case first:
		// The client going away must not fail the run its repeat will read.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), listedWriteTimeout)
		defer cancel()
		// Written from here, not from the record: that may hold only the counts.
		status, body := ui.performRun(ctx, run, paths, dryRun)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	default:
		ui.answerRun(w, r, run)
	}
}

type listedRequest struct {
	id     string
	paths  []string
	dryRun bool
}

// digest covers everything that changes what the request does: the dry run and
// the paths in order.
func (l listedRequest) digest() (sum [sha256.Size]byte) {
	h := sha256.New()
	_ = binary.Write(h, binary.BigEndian, l.dryRun)
	for _, path := range l.paths {
		_ = binary.Write(h, binary.BigEndian, uint32(len(path))) // #nosec G115 -- at most maxListedPathLen
		_, _ = io.WriteString(h, path)
	}
	h.Sum(sum[:0])
	return sum
}

// readListedRequest reads and checks the body, at most cleanupDecodeMax at once.
// On false the request has been answered.
func (ui *Server) readListedRequest(w http.ResponseWriter, r *http.Request) (listedRequest, bool) {
	ui.decodeOnce.Do(func() { ui.decodeSlots = make(chan struct{}, cleanupDecodeMax) })
	wait := time.NewTimer(cleanupDecodeWait)
	defer wait.Stop()
	select {
	case ui.decodeSlots <- struct{}{}:
		defer func() { <-ui.decodeSlots }()
	case <-wait.C:
		refuseBusy(w, "too_many_requests", "too many deletion requests are being read; try again")
		return listedRequest{}, false
	case <-r.Context().Done():
		refuseBusy(w, "too_many_requests", "too many deletion requests are being read; try again")
		return listedRequest{}, false
	}

	var req struct {
		DryRun    *bool           `json:"dryRun"`
		DryRun2   *bool           `json:"dry_run"`
		RequestID string          `json:"requestId"`
		Paths     json.RawMessage `json:"paths"`
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxListedBody))
	if err != nil {
		refuseBody(w, err, "invalid request body")
		return listedRequest{}, false
	}
	// The decoder replaces a bad byte with U+FFFD, which may name a sibling.
	if !utf8.Valid(data) {
		writeError(w, http.StatusBadRequest, "request body is not valid UTF-8")
		return listedRequest{}, false
	}
	if err := json.Unmarshal(data, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return listedRequest{}, false
	}
	var paths []string
	if err := json.Unmarshal(req.Paths, &paths); err != nil || paths == nil {
		writeError(w, http.StatusBadRequest, "paths must be an array of strings")
		return listedRequest{}, false
	}
	if len(paths) > maxListedPaths {
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("too many paths: %d sent, the limit is %d per request; select at most %d directories and repeat",
				len(paths), maxListedPaths, maxListedPaths))
		return listedRequest{}, false
	}
	for _, path := range paths {
		if len(path) > maxListedPathLen {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("a path is longer than %d bytes", maxListedPathLen))
			return listedRequest{}, false
		}
		if unnameablePath(path) {
			writeError(w, http.StatusBadRequest, unnameablePathError)
			return listedRequest{}, false
		}
	}
	if !requestIDPattern.MatchString(req.RequestID) {
		writeError(w, http.StatusBadRequest, "requestId must be 16 to 64 characters of A-Z, a-z, 0-9, _ or -")
		return listedRequest{}, false
	}

	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	} else if req.DryRun2 != nil {
		dryRun = *req.DryRun2
	}

	return listedRequest{id: req.RequestID, paths: paths, dryRun: dryRun}, true
}

func refuseBusy(w http.ResponseWriter, code, message string) {
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message, "code": code})
}

// refuseReusedID answers a request whose ID belongs to a different one.
func refuseReusedID(w http.ResponseWriter) {
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error": "this requestId was used for a different request; send a new one", "code": "request_id_reused"})
}

func (ui *Server) performRun(ctx context.Context, run *cleanupRun, paths []string, dryRun bool) (status int, body []byte) {
	// Kept if the run panics, so that waiting repeats are released.
	status, body = http.StatusInternalServerError, []byte(`{"error":"the deletion run did not finish"}`)
	var compact []byte
	defer func() { ui.cleanupRuns.finish(run, status, body, compact, ui.clock()) }()

	code, reply := ui.deleteListed(ctx, paths, dryRun)
	encoded, err := json.Marshal(reply)
	if err != nil {
		slog.Error("Failed to encode the deletion result", "error", err)
		return status, body
	}
	cleaned, _ := reply["cleaned"].(int)
	compact = compactResult(cleaned, countUnique(paths)-cleaned)
	return code, append(encoded, '\n')
}

// compactResult is what a repeat is told when the answer was too large to keep.
func compactResult(cleaned, notDeleted int) []byte {
	encoded, _ := json.Marshal(map[string]interface{}{ // strings and ints only
		"code": "result_too_large",
		"error": fmt.Sprintf("this run already finished: %d deleted, %d not deleted; "+
			"the result is too large to replay in full; refresh the list", cleaned, notDeleted),
		"cleaned":    cleaned,
		"notDeleted": notDeleted,
	})
	return append(encoded, '\n')
}

func countUnique(paths []string) int {
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		seen[path] = true
	}
	return len(seen)
}

// answerRun answers a repeat with the recorded result, waiting for it if needed.
func (ui *Server) answerRun(w http.ResponseWriter, r *http.Request, run *cleanupRun) {
	select {
	case <-run.done:
	default:
		if !ui.cleanupRuns.addWaiter(run) {
			refuseBusy(w, "run_in_progress",
				"this run is still in progress and enough requests are waiting for it; refresh the list later")
			return
		}
		defer ui.cleanupRuns.removeWaiter(run)
		select {
		case <-run.done:
		case <-r.Context().Done():
			return
		}
	}
	w.WriteHeader(run.status)
	_, _ = w.Write(run.body)
}

// deleteListed removes those of paths that one scan reports as past their grace
// period. A path is only ever matched against that scan, never used as given.
// A repeated path is handled and reported once.
func (ui *Server) deleteListed(ctx context.Context, paths []string, dryRun bool) (int, map[string]interface{}) {
	orphans, err := ui.agent.ListOrphans(ctx)
	if err != nil {
		slog.Error("Failed to scan for orphans in listed deletion", "error", err)
		return http.StatusInternalServerError, map[string]interface{}{"error": err.Error(), "code": "scan_failed"}
	}
	scanned := ui.countScannedDirectories()

	byPath := make(map[string]OrphanInfo, len(orphans))
	eligible := 0
	for _, orphan := range orphans {
		byPath[orphan.Path] = orphan
		if orphan.CanDelete {
			eligible++
		}
	}

	cleaned := 0
	seen := make(map[string]bool, len(paths))
	results := make([]orphanResult, 0, len(paths))
	for _, path := range paths {
		if seen[path] {
			continue
		}
		seen[path] = true
		result := orphanResult{Path: path}
		orphan, found := byPath[path]
		switch {
		case !found:
			result.Code = "not_found"
		case !orphan.CanDelete:
			result.Code = "grace_period"
		case dryRun:
			result.Code = "would_delete"
		default:
			// RemoveOrphan audits its own failures.
			if err := ui.agent.RemoveOrphan(orphan); err != nil {
				slog.Error("Failed to remove listed orphan", "path", orphan.Path, "error", err)
				result.Code, result.Error = "failed", err.Error()
				break
			}
			if logger := ui.agent.AuditLogger(); logger != nil {
				logger.LogCleanup(orphan.Path, orphan.DirName, 0, nil)
			}
			slog.Info("Orphan deleted via UI", "path", orphan.Path, "size", orphan.SizeStr)
			result.Code = "deleted"
			cleaned++
		}
		results = append(results, result)
	}

	return http.StatusOK, map[string]interface{}{
		"scanned":  scanned,
		"orphaned": len(orphans),
		"eligible": eligible,
		"skipped":  len(orphans) - eligible,
		"cleaned":  cleaned,
		"results":  results,
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func refuseBody(w http.ResponseWriter, err error, message string) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	writeError(w, http.StatusBadRequest, message)
}
