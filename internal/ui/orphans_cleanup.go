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
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sync"
	"time"
)

// Limits of a listed deletion.
const (
	maxListedBody      = 4 << 20
	listedWriteTimeout = 10 * time.Minute

	cleanupRunTTL      = 5 * time.Minute
	cleanupRunsMax     = 32
	cleanupRunsMaxSize = 16 << 20
)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

// D2: listed deletion is idempotent per requestId. A browser re-sends a POST by
// itself when the connection drops before the answer; without this the second
// request reports not_found for everything the first one deleted. A repeat gets
// the first run's answer, waiting for it if it is still running. Cost: up to
// cleanupRunsMax answers (cleanupRunsMaxSize bytes, or the newest one if that
// alone is larger) stay in memory for cleanupRunTTL. The record is per process:
// after a restart, on another replica, or once evicted, a repeat runs again and
// answers not_found for what is already gone. The repeat's body is not compared
// with the first one. An ID reveals nothing new: reading a record needs the same
// authentication as running the deletion and listing the orphans. Escape hatch:
// send a new requestId to force a new run.
type cleanupRuns struct {
	mu       sync.Mutex
	byID     map[string]*cleanupRun
	finished []*cleanupRun // oldest first; running ones are never evicted
	size     int
}

type cleanupRun struct {
	id     string
	done   chan struct{} // closed once status and body are set
	status int
	body   []byte
	at     time.Time // when it finished
}

// get returns the run recorded for id. With claim, it records a new one if there
// is none, and first reports that the caller has to perform it.
func (c *cleanupRuns) get(id string, now time.Time, claim bool) (run *cleanupRun, first bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evict(now)
	if run = c.byID[id]; run != nil || !claim {
		return run, false
	}
	if c.byID == nil {
		c.byID = make(map[string]*cleanupRun)
	}
	run = &cleanupRun{id: id, done: make(chan struct{})}
	c.byID[id] = run
	return run, true
}

func (c *cleanupRuns) finish(run *cleanupRun, status int, body []byte, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	run.status, run.body, run.at = status, body, now
	c.finished = append(c.finished, run)
	c.size += len(body)
	close(run.done)
	c.evict(now)
}

func (c *cleanupRuns) evict(now time.Time) {
	for len(c.finished) > 0 {
		oldest := c.finished[0]
		if now.Sub(oldest.at) < cleanupRunTTL && len(c.finished) <= cleanupRunsMax &&
			(c.size <= cleanupRunsMaxSize || len(c.finished) == 1) {
			return
		}
		c.finished[0] = nil
		c.finished = c.finished[1:]
		c.size -= len(oldest.body)
		delete(c.byID, oldest.id)
	}
}

// orphanResult says what happened to one requested path. Code is one of
// "deleted", "would_delete" (dryRun), "not_found", "grace_period",
// "duplicate" or "failed"; Error is set for "failed".
type orphanResult struct {
	Path  string `json:"path"`
	Code  string `json:"code"`
	Error string `json:"error,omitempty"`
}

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

	var req struct {
		DryRun    *bool           `json:"dryRun"`
		DryRun2   *bool           `json:"dry_run"`
		RequestID string          `json:"requestId"`
		Paths     json.RawMessage `json:"paths"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxListedBody))
	if err := dec.Decode(&req); err != nil {
		refuseBody(w, err, "invalid request body")
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		refuseBody(w, err, "invalid request body")
		return
	}
	var paths []string
	if err := json.Unmarshal(req.Paths, &paths); err != nil || paths == nil {
		writeError(w, http.StatusBadRequest, "paths must be an array of strings")
		return
	}
	if !requestIDPattern.MatchString(req.RequestID) {
		writeError(w, http.StatusBadRequest, "requestId must be 16 to 64 characters of A-Z, a-z, 0-9, _ or -")
		return
	}

	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	} else if req.DryRun2 != nil {
		dryRun = *req.DryRun2
	}

	// Looked up before the checks below: they can change after the first run,
	// and a repeat of it must not be told that nothing was deleted.
	if run, _ := ui.cleanupRuns.get(req.RequestID, ui.clock(), false); run != nil {
		answerRun(w, r, run)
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

	run, first := ui.cleanupRuns.get(req.RequestID, ui.clock(), true)
	if first {
		// The client going away must not fail the run its repeat will read.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), listedWriteTimeout)
		defer cancel()
		ui.performRun(ctx, run, paths, dryRun)
	}
	answerRun(w, r, run)
}

func (ui *Server) performRun(ctx context.Context, run *cleanupRun, paths []string, dryRun bool) {
	// Kept if the run panics, so that waiting repeats are released.
	status, body := http.StatusInternalServerError, []byte(`{"error":"the deletion run did not finish"}`)
	defer func() { ui.cleanupRuns.finish(run, status, body, ui.clock()) }()

	code, reply := ui.deleteListed(ctx, paths, dryRun)
	encoded, err := json.Marshal(reply)
	if err != nil {
		slog.Error("Failed to encode the deletion result", "error", err)
		return
	}
	status, body = code, append(encoded, '\n')
}

func answerRun(w http.ResponseWriter, r *http.Request, run *cleanupRun) {
	select {
	case <-run.done:
		w.WriteHeader(run.status)
		_, _ = w.Write(run.body)
	case <-r.Context().Done():
	}
}

// deleteListed removes those of paths that one scan reports as past their grace
// period. A path is only ever matched against that scan, never used as given.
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
		result := orphanResult{Path: path}
		orphan, found := byPath[path]
		switch {
		case seen[path]:
			result.Code = "duplicate"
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
		seen[path] = true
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
