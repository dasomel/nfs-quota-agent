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

// Package history provides historical data collection, persistence, and analysis
// for NFS directory quota usage. It calculates usage trends and statistics
// to support dashboard visualizations.
package history

import (
	"cmp"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/status"
	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// UsageHistory represents a single usage snapshot
type UsageHistory struct {
	Timestamp time.Time `json:"timestamp"`
	Path      string    `json:"path"`
	DirName   string    `json:"dirName"`
	Used      uint64    `json:"used"`
	Quota     uint64    `json:"quota"`
	UsedPct   float64   `json:"usedPct"`
}

// Data is the v0.7.0 file layout, still read for migration.
type Data struct {
	Entries []UsageHistory `json:"entries"`
}

// TrendData represents usage trend for a path
type TrendData struct {
	Path       string         `json:"path"`
	DirName    string         `json:"dirName"`
	Current    uint64         `json:"current"`
	CurrentStr string         `json:"currentStr"`
	Quota      uint64         `json:"quota"`
	QuotaStr   string         `json:"quotaStr"`
	Change24h  int64          `json:"change24h"`
	Change7d   int64          `json:"change7d"`
	Change30d  int64          `json:"change30d"`
	Trend      string         `json:"trend"` // "up", "down", "stable"
	History    []UsageHistory `json:"history"`
	// ChangeWindows says, for "24h", "7d" and "30d", what each change was
	// really measured over.
	ChangeWindows map[string]ChangeWindow `json:"changeWindows"`
}

// ChangeWindow describes the baseline of one change figure.
type ChangeWindow struct {
	// SpanSeconds is the time between the baseline sample and the current one.
	SpanSeconds int64 `json:"spanSeconds"`
	// Complete is false when no sample is as old as the window, so the change
	// covers only SpanSeconds.
	Complete bool `json:"complete"`
}

// Coverage says how far back the samples of a path go.
type Coverage struct {
	AvailableFrom string `json:"availableFrom,omitempty"`
	// Complete is false when the requested start precedes the oldest sample.
	Complete bool `json:"complete"`
}

// trendWindow is what a trend's History and changes look back over.
const trendWindow = 30 * 24 * time.Hour

// maxTrendPoints bounds the samples one GetAllTrends response carries, so that
// building it stays within the chart's memory limit.
const maxTrendPoints = 50_000

// Store manages usage history storage
type Store struct {
	filePath  string
	interval  time.Duration
	retention time.Duration
	maxPoints int
	now       func() time.Time
	// series holds each path's samples, oldest first; total counts them all.
	series map[string][]point
	total  int
	mu     sync.RWMutex
	// saveMu keeps two Records from writing the temporary file at once.
	saveMu sync.Mutex
	// unloaded is set while the file exists but could not be read; guarded by
	// saveMu once the store is in use.
	unloaded bool
	// Test seams for the two steps that make a save durable.
	syncFile func(*os.File) error
	rename   func(from, to string) error
}

// NewStore creates a new history store
func NewStore(filePath string, interval, retention time.Duration) (*Store, error) {
	// Ensure directory exists. Group-readable (0750) rather than
	// world-readable, matching the audit log directory's permissions.
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return nil, err
	}

	store := &Store{
		filePath:  filePath,
		interval:  interval,
		retention: retention,
		maxPoints: maxPoints,
		now:       time.Now,
		series:    map[string][]point{},
		syncFile:  (*os.File).Sync,
		rename:    os.Rename,
	}

	// Load existing data
	if err := store.load(); err != nil {
		slog.Warn("Failed to load existing history", "error", err)
	}

	return store, nil
}

// Interval returns the collection interval
func (h *Store) Interval() time.Duration {
	return h.interval
}

// Record records current usage snapshot
func (h *Store) Record(usages []status.DirUsage) error {
	h.saveMu.Lock()
	defer h.saveMu.Unlock()

	// D9: a file that is there but could not be read is intact, so it is never
	// saved over; the load is tried again each time, and NewStore has logged
	// the reason once. Cost: nothing is collected until it can be read.
	if h.unloaded {
		err := h.load()
		if h.unloaded {
			return nil
		}
		if err != nil {
			slog.Warn("Failed to load existing history", "error", err)
		} else {
			slog.Info("History file readable again")
		}
	}

	h.add(usages)
	return h.save()
}

// add appends a snapshot and compacts.
func (h *Store) add(usages []status.DirUsage) {
	h.mu.Lock()
	defer h.mu.Unlock()

	now := h.now()
	for _, u := range usages {
		p := point{ms: now.UnixMilli(), used: u.Used, quota: u.Quota}
		points := h.series[u.Path]
		// The wall clock can step back.
		i, _ := slices.BinarySearchFunc(points, p.ms+1, func(e point, ms int64) int { return cmp.Compare(e.ms, ms) })
		h.series[u.Path] = slices.Insert(points, i, p)
	}
	h.compactUnlocked(now)
}

func comparePoints(a, b point) int { return cmp.Compare(a.ms, b.ms) }

func entryOf(path string, p point) UsageHistory {
	e := UsageHistory{
		Timestamp: time.UnixMilli(p.ms),
		Path:      path,
		DirName:   filepath.Base(path),
		Used:      p.used,
		Quota:     p.quota,
	}
	if p.quota > 0 {
		e.UsedPct = float64(p.used) / float64(p.quota) * 100
	}
	return e
}

// queryUnlocked returns history entries for path within the time range.
// Caller must hold at least h.mu.RLock().
func (h *Store) queryUnlocked(path string, start, end time.Time) []UsageHistory {
	var result []UsageHistory
	for _, p := range h.series[path] {
		e := entryOf(path, p)
		if !start.IsZero() && e.Timestamp.Before(start) {
			continue
		}
		if !end.IsZero() && e.Timestamp.After(end) {
			continue
		}
		result = append(result, e)
	}
	return result
}

// Query returns history for a specific path
func (h *Store) Query(path string, start, end time.Time) []UsageHistory {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.queryUnlocked(path, start, end)
}

// Coverage reports whether path's samples reach back to start.
func (h *Store) Coverage(path string, start time.Time) Coverage {
	h.mu.RLock()
	defer h.mu.RUnlock()
	points := h.series[path]
	if len(points) == 0 {
		return Coverage{}
	}
	oldest := time.UnixMilli(points[0].ms)
	return Coverage{AvailableFrom: oldest.Format(time.RFC3339), Complete: !oldest.After(start)}
}

// getTrendUnlocked calculates trend for path, with at most limit History
// samples (0 means all). Caller must hold h.mu.RLock().
func (h *Store) getTrendUnlocked(path string, limit int) *TrendData {
	now := h.now()
	history := h.queryUnlocked(path, now.Add(-trendWindow), now)

	if len(history) == 0 {
		return nil
	}

	current := history[len(history)-1]

	trend := &TrendData{
		Path:          path,
		DirName:       current.DirName,
		Current:       current.Used,
		CurrentStr:    util.FormatBytes(int64(current.Used)),
		Quota:         current.Quota,
		QuotaStr:      util.FormatBytes(int64(current.Quota)),
		History:       thinForResponse(history, now, limit),
		ChangeWindows: map[string]ChangeWindow{},
	}

	change := func(name string, window time.Duration) int64 {
		delta, w := calculateChange(h.series[path], current, now.Add(-window))
		trend.ChangeWindows[name] = w
		return delta
	}
	trend.Change24h = change("24h", 24*time.Hour)
	trend.Change7d = change("7d", 7*24*time.Hour)
	trend.Change30d = change("30d", trendWindow)

	if trend.Change24h > 0 {
		trend.Trend = "up"
	} else if trend.Change24h < 0 {
		trend.Trend = "down"
	} else {
		trend.Trend = "stable"
	}

	return trend
}

// thinForResponse keeps at most about limit samples, a third for each of the
// last day, the rest of the week and the rest of the month, so that every range
// the dashboard draws from this has points. The newest of each is kept.
func thinForResponse(history []UsageHistory, now time.Time, limit int) []UsageHistory {
	if limit <= 0 || len(history) <= limit {
		return history
	}
	share := max(limit/3, 1)
	var result []UsageHistory
	start := 0
	for _, age := range []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, 0} {
		end := len(history)
		if age > 0 {
			end = sort.Search(len(history), func(i int) bool { return history[i].Timestamp.After(now.Add(-age)) })
		}
		part := history[start:end]
		step := max((len(part)+share-1)/share, 1)
		for i := (len(part) - 1) % step; i >= 0 && i < len(part); i += step {
			result = append(result, part[i])
		}
		start = end
	}
	return result
}

// GetTrend calculates usage trend for a path
func (h *Store) GetTrend(path string) *TrendData {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.getTrendUnlocked(path, 0)
}

// calculateChange measures from the newest sample not younger than since, or
// from the oldest one there is, and says which.
func calculateChange(points []point, current UsageHistory, since time.Time) (int64, ChangeWindow) {
	i := sort.Search(len(points), func(i int) bool { return points[i].ms > since.UnixMilli() }) - 1
	complete := i >= 0
	base := points[max(i, 0)]
	return int64(current.Used) - int64(base.used), ChangeWindow{
		SpanSeconds: max(current.Timestamp.UnixMilli()-base.ms, 0) / 1000,
		Complete:    complete,
	}
}

// GetAllTrends returns trends for all tracked paths
func (h *Store) GetAllTrends() []TrendData {
	h.mu.RLock()
	defer h.mu.RUnlock()

	limit := max(maxTrendPoints/max(len(h.series), 1), 6)

	var trends []TrendData
	for path := range h.series {
		if trend := h.getTrendUnlocked(path, limit); trend != nil {
			trends = append(trends, *trend)
		}
	}

	// By current usage, descending; the path settles ties, so that a reload of
	// the dashboard does not reshuffle equal rows.
	sort.Slice(trends, func(i, j int) bool {
		if trends[i].Current != trends[j].Current {
			return trends[i].Current > trends[j].Current
		}
		return trends[i].Path < trends[j].Path
	})

	return trends
}

// GetHistoryStats returns statistics about stored history
func (h *Store) GetHistoryStats() map[string]interface{} {
	h.mu.RLock()
	defer h.mu.RUnlock()

	if h.total == 0 {
		return map[string]interface{}{
			"entries":   0,
			"paths":     0,
			"oldestStr": "-",
			"newestStr": "-",
		}
	}

	var oldestMS, newestMS int64
	for _, points := range h.series {
		if oldestMS == 0 || points[0].ms < oldestMS {
			oldestMS = points[0].ms
		}
		newestMS = max(newestMS, points[len(points)-1].ms)
	}
	oldest, newest := time.UnixMilli(oldestMS), time.UnixMilli(newestMS)

	return map[string]interface{}{
		"entries":   h.total,
		"paths":     len(h.series),
		"oldest":    oldest,
		"newest":    newest,
		"oldestStr": oldest.Format(time.RFC3339),
		"newestStr": newest.Format(time.RFC3339),
		"retention": h.retention.String(),
		"interval":  h.interval.String(),
	}
}
