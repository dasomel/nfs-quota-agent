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
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	fileVersion = 2
	// maxFileBytes is the largest file load reads. maxPoints samples take about
	// 25 MB at most plus the paths; a v0.7.0 file (100000 entries) is smaller.
	maxFileBytes = 64 << 20
	// maxUnreadable is how many set-aside files are kept.
	maxUnreadable = 3
)

var errTooLarge = fmt.Errorf("larger than %d bytes", maxFileBytes)

// load reads history from file. A file that cannot be understood is set aside,
// so that the next save does not destroy it. It leaves unloaded set if the file
// is still in place and unread.
func (h *Store) load() error {
	h.unloaded = true
	file, err := os.Open(filepath.Clean(h.filePath))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			h.unloaded = false
			return nil
		}
		return err
	}
	defer func() { _ = file.Close() }()

	// A file that is too large is not decoded at all.
	if info, err := file.Stat(); err == nil && info.Mode().IsRegular() && info.Size() > maxFileBytes {
		return h.setAside(errTooLarge)
	}
	limited := &io.LimitedReader{R: file, N: maxFileBytes + 1}
	reader := &errorReader{r: limited}
	version, series, err := decodeFile(reader)
	// The rest is read whatever the content was: a file that cannot be read to
	// its end is left in place (D9), not set aside.
	_, _ = io.Copy(io.Discard, reader)
	switch {
	case reader.err != nil:
		return reader.err
	case limited.N <= 0:
		err = errTooLarge
	case err == nil && version > fileVersion:
		err = fmt.Errorf("unknown format version %d", version)
	}
	if err != nil {
		return h.setAside(err)
	}
	h.unloaded = false

	h.mu.Lock()
	defer h.mu.Unlock()

	h.series = series
	h.total = 0
	for _, points := range h.series {
		slices.SortStableFunc(points, comparePoints)
		h.total += len(points)
	}

	slog.Info("Loaded history data", "entries", h.total)
	return nil
}

// errorReader keeps the first read error, which the decoder's error would hide.
type errorReader struct {
	r   io.Reader
	err error
}

func (e *errorReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && e.err == nil {
		e.err = err
	}
	return n, err
}

// setAside renames the file that cause made unreadable. D10: each gets a name
// of its own, so that a second failure does not overwrite the first copy, and
// only the newest maxUnreadable stay, so that the state directory cannot fill
// up. Cost: the fourth removes the first.
func (h *Store) setAside(cause error) error {
	prefix := h.filePath + ".unreadable."
	aside := prefix + time.Now().UTC().Format("20060102T150405.000000000")
	if err := h.rename(h.filePath, aside); err != nil {
		return errors.Join(cause, err)
	}
	h.unloaded = false
	cause = fmt.Errorf("history file set aside as %s: %w", aside, cause)

	dir := filepath.Dir(h.filePath)
	entries, err := os.ReadDir(dir) // sorted by name, so oldest first
	if err != nil {
		return errors.Join(cause, err)
	}
	var copies []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(prefix)) {
			copies = append(copies, filepath.Join(dir, e.Name()))
		}
	}
	for _, old := range copies[:max(len(copies)-maxUnreadable, 0)] {
		cause = errors.Join(cause, os.Remove(old))
	}
	return cause
}

// save replaces the file atomically. It streams, so that the file is never
// held in memory whole. Caller holds saveMu.
func (h *Store) save() (err error) {
	tmpPath := h.filePath + ".tmp"
	file, err := os.OpenFile(filepath.Clean(tmpPath), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = file.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	w := bufio.NewWriter(file)
	if err := h.encode(w); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	// Without the sync a power cut can leave the renamed file empty.
	if err := h.syncFile(file); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := h.rename(tmpPath, h.filePath); err != nil {
		return err
	}
	// The rename is durable only once the directory is.
	dir, err := os.Open(filepath.Dir(h.filePath))
	if err != nil {
		return err
	}
	return errors.Join(h.syncFile(dir), dir.Close())
}

func (h *Store) encode(w *bufio.Writer) error {
	h.mu.RLock()
	defer h.mu.RUnlock()

	// bufio keeps the first write error and Flush reports it.
	_, _ = fmt.Fprintf(w, `{"version":%d,"series":[`, fileVersion)
	separator := ""
	var buf []byte
	for path, points := range h.series {
		name, err := json.Marshal(path)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(w, `%s{"path":%s,"points":[`, separator, name)
		separator = ","
		for i, p := range points {
			buf = buf[:0]
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = append(buf, '[')
			buf = strconv.AppendInt(buf, p.ms, 10)
			buf = append(buf, ',')
			buf = strconv.AppendUint(buf, p.used, 10)
			buf = append(buf, ',')
			buf = strconv.AppendUint(buf, p.quota, 10)
			buf = append(buf, ']')
			_, _ = w.Write(buf)
		}
		_, _ = w.WriteString("]}")
	}
	_, _ = w.WriteString("]}")
	return nil
}
