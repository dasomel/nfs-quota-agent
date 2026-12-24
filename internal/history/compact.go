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

package history

import (
	"cmp"
	"slices"
	"time"
)

// D1: samples thin out with age instead of being capped in arrival order, which
// lost the 30-day baseline from 12 directories on. Every sample is kept for the
// rawWindow, then the last one of each hour, of each 6 hours, and of each day.
// Reason: 500 directories x 30 days at 5 minutes is 4.3M raw samples. Cost: a
// 7-day baseline is up to 1h old, a 30-day one up to 6h. A kept sample is
// always a measured one, never an average.
const (
	// rawWindow and the other limits run past 24h/7d/30d so that each
	// comparison finds its baseline in the finer tier.
	rawWindow    = 25 * time.Hour
	hourlyWindow = 8 * 24 * time.Hour
	sixHWindow   = 31 * 24 * time.Hour

	// D2: hard bound on samples held in memory and in the file. At the default
	// 30 days and 5 minutes a directory needs about 560, so about 700
	// directories fit without coarsening. Beyond that the bucket sizes double,
	// up to maxScale, where a directory needs at most (rawWindow/40m=38) +
	// (7 days/8h=21) + (22 days/48h=11) + the 30-day baseline + one partly
	// filled bucket per tier, under 80: the 30-day comparison is guaranteed
	// for 5000 directories (maxPoints/80) at these defaults. Above that
	// dropOldestUnlocked loses history. Cost: 24 bytes a sample in memory
	// (under 10 MiB, 2x with slice growth slack) and about 40 bytes in the
	// file. Escape hatch: raise --history-interval, which lowers the samples a
	// directory needs.
	maxPoints = 400_000
	maxScale  = 8
)

// point is one sample. Path and DirName live on the series.
type point struct {
	ms          int64
	used, quota uint64
}

// bucket is the thinning interval for a sample of the given age; 0 keeps all.
func bucket(age, interval time.Duration, scale int) time.Duration {
	var size time.Duration
	switch {
	case age <= rawWindow:
		if scale == 1 {
			return 0
		}
		size = interval
	case age <= hourlyWindow:
		size = time.Hour
	case age <= sixHWindow:
		size = 6 * time.Hour
	default:
		size = 24 * time.Hour
	}
	return size * time.Duration(scale)
}

// anchorIndex is the newest sample at or before since, -1 if there is none. It
// is the baseline of a change measured from since; while there is none, the
// oldest sample stands in (see calculateChange).
func anchorIndex(points []point, since int64) int {
	i, _ := slices.BinarySearchFunc(points, since+1, func(p point, ms int64) int { return cmp.Compare(p.ms, ms) })
	return i - 1
}

// thinSeries compacts points (oldest first) in place.
func thinSeries(points []point, now time.Time, retention, interval time.Duration, scale int) []point {
	anchorAge := min(retention, trendWindow)
	// D3: one bucket beyond the retention is kept. Without it the oldest sample
	// is always younger than the retention, so a comparison over the whole
	// retention has no baseline.
	limit := retention + max(bucket(retention, interval, scale), interval)
	if retention <= trendWindow {
		// D5: the baseline is chosen by position, not by an age limit: the
		// newest sample that is as old as the window stays until a later one
		// gets that old. An age limit of one bucket at the current scale threw
		// it away in the first pass of compactUnlocked, before the coarser
		// spacing of its successor was taken into account. The limit is then
		// only for directories that are gone or were not collected. Cost: they
		// stay up to two of the coarsest buckets longer (4 days at defaults).
		if i := anchorIndex(points, now.Add(-anchorAge).UnixMilli()); i > 0 {
			points = points[:copy(points, points[i:])]
		}
		limit = retention + 2*max(bucket(retention, interval, maxScale), interval)
	}
	n := 0
	var lastSize time.Duration
	var lastKey int64
	var lastOld bool
	for _, p := range points {
		age := now.Sub(time.UnixMilli(p.ms))
		if age > limit {
			continue
		}
		size := bucket(age, interval, scale)
		// D6: a sample as old as the window is never replaced by a younger one
		// of the same bucket.
		old := age >= anchorAge
		var key int64
		if ms := size.Milliseconds(); ms > 0 {
			key = p.ms / ms
			// D7: the last sample of a period stands for it. Usage is a level,
			// not a flow, so this is its value at the end of the period, and
			// the newest sample always survives. Cost: peaks within a period
			// are not kept.
			// The oldest sample of all is not replaced either (n > 1): until
			// a later one is as old as the window it is the only one that
			// will be, on the day the directory turns that old.
			if n > 1 && size == lastSize && key == lastKey && old == lastOld {
				points[n-1] = p
				continue
			}
		} else {
			size = 0
		}
		points[n] = p
		n++
		lastSize, lastKey, lastOld = size, key, old
	}
	return points[:n]
}

// compactUnlocked applies retention, thinning and maxPoints. Caller holds mu.
func (h *Store) compactUnlocked(now time.Time) {
	for scale := 1; ; scale *= 2 {
		h.total = 0
		for path, points := range h.series {
			points = thinSeries(points, now, h.retention, h.interval, scale)
			if len(points) == 0 {
				delete(h.series, path)
				continue
			}
			h.series[path] = points
			h.total += len(points)
		}
		if h.total <= h.maxPoints {
			return
		}
		if scale >= maxScale {
			break
		}
	}
	h.dropOldestUnlocked(now)
}

// The classes dropOldestUnlocked empties, one after the other.
const (
	dropBetween  = iota // neither of the two below
	dropBaseline        // the sample the longest comparison is measured from
	dropNewest
	dropClasses
)

func dropClass(i, n, anchor int) int {
	switch i {
	case n - 1:
		return dropNewest
	case anchor:
		return dropBaseline
	}
	return dropBetween
}

// dropOldestUnlocked is the last resort. D8: it removes exactly the excess, in
// the order in-between samples, then 30-day baselines, then newest samples,
// each oldest first and then by path. The order is total, so it ends whatever
// the timestamps are (the clock can have stepped back). Cost: the in-between
// samples are also the future baselines, so above the guaranteed scale the
// 30-day comparison becomes incomplete, which the response says.
func (h *Store) dropOldestUnlocked(now time.Time) {
	since := now.Add(-min(h.retention, trendWindow)).UnixMilli()
	type candidate struct {
		ms   int64
		path string
	}
	for class := range dropClasses {
		excess := h.total - h.maxPoints
		if excess <= 0 {
			return
		}
		var found []candidate
		for path, points := range h.series {
			anchor := max(anchorIndex(points, since), 0)
			for i, p := range points {
				if dropClass(i, len(points), anchor) == class {
					found = append(found, candidate{p.ms, path})
				}
			}
		}
		slices.SortFunc(found, func(a, b candidate) int {
			return cmp.Or(cmp.Compare(a.ms, b.ms), cmp.Compare(a.path, b.path))
		})
		drop := map[string]int{}
		for _, c := range found[:min(excess, len(found))] {
			drop[c.path]++
		}
		for path, count := range drop {
			points := h.series[path]
			anchor := max(anchorIndex(points, since), 0)
			kept := points[:0]
			for i, p := range points {
				if count > 0 && dropClass(i, len(points), anchor) == class {
					count--
					h.total--
					continue
				}
				kept = append(kept, p)
			}
			if len(kept) == 0 {
				delete(h.series, path)
				continue
			}
			h.series[path] = kept
		}
	}
}
