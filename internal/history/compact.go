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

import "time"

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
	// up to maxScale, and only then are the oldest samples dropped. Cost: 24
	// bytes a sample in memory (under 10 MiB, 2x with slice growth slack) and
	// about 40 bytes in the file. Escape hatch: raise --history-interval or
	// lower --history-retention.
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

// thinSeries compacts points (oldest first) in place.
func thinSeries(points []point, now time.Time, retention, interval time.Duration, scale int) []point {
	// D3: one bucket beyond the retention is kept. Without it the oldest sample
	// is always younger than the retention, so a comparison over the whole
	// retention has no baseline.
	limit := retention + max(bucket(retention, interval, scale), interval)
	n := 0
	var lastSize time.Duration
	var lastKey int64
	for _, p := range points {
		age := now.Sub(time.UnixMilli(p.ms))
		if age > limit {
			continue
		}
		size := bucket(age, interval, scale)
		var key int64
		if ms := size.Milliseconds(); ms > 0 {
			key = p.ms / ms
			if n > 0 && size == lastSize && key == lastKey {
				points[n-1] = p
				continue
			}
		} else {
			size = 0
		}
		points[n] = p
		n++
		lastSize, lastKey = size, key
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

// dropOldestUnlocked is the last resort: it cuts the same span off every
// directory, a twentieth at a time, until the bound holds.
func (h *Store) dropOldestUnlocked(now time.Time) {
	for h.total > h.maxPoints {
		oldest := now.UnixMilli()
		for _, points := range h.series {
			oldest = min(oldest, points[0].ms)
		}
		cut := oldest + max((now.UnixMilli()-oldest)/20, 1)
		h.total = 0
		for path, points := range h.series {
			n := 0
			for n < len(points) && points[n].ms < cut {
				n++
			}
			if n == len(points) {
				delete(h.series, path)
				continue
			}
			h.series[path] = points[:copy(points, points[n:])]
			h.total += len(h.series[path])
		}
	}
}
