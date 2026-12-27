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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// D11: the file is decoded one sample at a time, straight into points. Reason:
// reading a v0.7.0 file whole and unmarshalling it took more than the chart's
// memory limit, so the first start after an upgrade was killed before the file
// could be converted, on every restart. Cost: what json.Unmarshal did by itself
// is spelled out here; keys match without regard to case, unknown ones are
// ignored, null means empty, and the last of two equal keys wins (Unmarshal
// also let the elements of a repeated array inherit fields from the first one;
// no version of the agent writes a key twice).

// decodeFile reads both layouts, "series" (version 2) and "entries" (v0.7.0),
// in any key order. The samples of a path are in file order, those of
// "entries" first. On an error nothing is returned.
func decodeFile(r io.Reader) (version int, series map[string][]point, err error) {
	dec := json.NewDecoder(r)
	entries, series := map[string][]point{}, map[string][]point{}
	err = decodeObject(dec, func(key string) error {
		switch {
		case strings.EqualFold(key, "version"):
			return dec.Decode(&version)
		case strings.EqualFold(key, "entries"):
			clear(entries)
			return decodeArray(dec, func() error {
				var e UsageHistory
				if err := dec.Decode(&e); err != nil {
					return err
				}
				entries[e.Path] = append(entries[e.Path], point{ms: e.Timestamp.UnixMilli(), used: e.Used, quota: e.Quota})
				return nil
			})
		case strings.EqualFold(key, "series"):
			clear(series)
			return decodeArray(dec, func() error { return decodeSeries(dec, series) })
		}
		return skipValue(dec)
	})
	if err != nil {
		return 0, nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return 0, nil, errors.New("data after the top-level value")
	}
	for path, points := range series {
		if old, ok := entries[path]; ok {
			points = append(old, points...)
		}
		entries[path] = points
	}
	return version, entries, nil
}

// decodeSeries reads one element of "series" into series.
func decodeSeries(dec *json.Decoder, series map[string][]point) error {
	var path string
	var points []point
	err := decodeObject(dec, func(key string) error {
		switch {
		case strings.EqualFold(key, "path"):
			return dec.Decode(&path)
		case strings.EqualFold(key, "points"):
			points = points[:0]
			return decodeArray(dec, func() error {
				// [unix milliseconds, used bytes, quota bytes]
				var p [3]uint64
				if err := dec.Decode(&p); err != nil {
					return err
				}
				points = append(points, point{ms: int64(p[0]), used: p[1], quota: p[2]}) //nolint:gosec // a wrapped value is pruned as too old
				return nil
			})
		}
		return skipValue(dec)
	})
	if err != nil || len(points) == 0 {
		return err
	}
	if old, ok := series[path]; ok {
		points = append(old, points...)
	}
	series[path] = points
	return nil
}

func skipValue(dec *json.Decoder) error {
	var skipped json.RawMessage
	return dec.Decode(&skipped)
}

// decodeObject calls field for each key of the next value, which must be an
// object or null. field consumes the key's value.
func decodeObject(dec *json.Decoder, field func(key string) error) error {
	return decodeComposite(dec, '{', func() error {
		token, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return fmt.Errorf("unexpected %v, want a key", token)
		}
		return field(key)
	})
}

// decodeArray calls element for each element of the next value, which must be
// an array or null. element consumes it.
func decodeArray(dec *json.Decoder, element func() error) error {
	return decodeComposite(dec, '[', element)
}

func decodeComposite(dec *json.Decoder, open json.Delim, next func() error) error {
	token, err := dec.Token()
	if err != nil {
		// Also io.EOF: the value is missing.
		return fmt.Errorf("incomplete file: %w", err)
	}
	if token == nil {
		return nil
	}
	if token != open {
		return fmt.Errorf("unexpected %v, want %v", token, open)
	}
	for dec.More() {
		if err := next(); err != nil {
			return err
		}
	}
	// The closing delimiter; a truncated file fails here.
	if _, err := dec.Token(); err != nil {
		return fmt.Errorf("incomplete file: %w", err)
	}
	return nil
}
