package ui

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// xfsVolumes answers df and the XFS report for n projects.
type xfsVolumes struct{ report []byte }

func (r xfsVolumes) Run(name string, args ...string) ([]byte, error) {
	switch {
	case name == "df":
		return []byte("Filesystem Type\n/dev/x xfs\n"), nil
	case strings.Contains(strings.Join(args, " "), "report"):
		return r.report, nil
	}
	return []byte("  Enforcement: ON\n"), nil
}

type mappedFiles struct {
	*fakeAgent
	projects, projid string
}

func (m mappedFiles) ProjectsFile() string { return m.projects }
func (m mappedFiles) ProjidFile() string   { return m.projid }

// answerVolumes is the number of volumes the measurements are made with.
const answerVolumes = 20000

// envInt is the number in the environment variable name, or def.
func envInt(tb testing.TB, name string, def int) int {
	tb.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		tb.Fatalf("%s: %v", name, err)
	}
	return n
}

// fillVolume puts files empty files into dir, and subDirs subdirectories of 100
// empty files each.
func fillVolume(tb testing.TB, dir string, files, subDirs int) {
	tb.Helper()
	create := func(dir string, n int) {
		for i := range n {
			// #nosec G703 -- under the developer's own ANSWER_BASE, opt-in measurement
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%05d", i)), nil, 0o600); err != nil {
				tb.Fatal(err)
			}
		}
	}
	create(dir, files)
	for i := range subDirs {
		sub := filepath.Join(dir, fmt.Sprintf("sub%d", i))
		// #nosec G703 -- under the developer's own ANSWER_BASE, opt-in measurement
		if err := os.Mkdir(sub, 0o750); err != nil {
			tb.Fatal(err)
		}
		create(sub, 100)
	}
}

// answerHandler is the real handler over n directories, limits and PVs.
// ANSWER_BASE is where to make them (a temp dir by default; a directory that is
// already there is used as it is), ANSWER_FILES and ANSWER_SUBDIRS what each
// holds.
func answerHandler(tb testing.TB, n int) http.Handler {
	tb.Helper()
	base := os.Getenv("ANSWER_BASE")
	if base == "" {
		base = tb.TempDir()
	}
	files, subDirs := envInt(tb, "ANSWER_FILES", 0), envInt(tb, "ANSWER_SUBDIRS", 0)
	var report, projects, projid bytes.Buffer
	list := &v1.PersistentVolumeList{}
	for i := range n {
		dir := fmt.Sprintf("ns%d-claim-%d", i%20, i)
		// #nosec G703 -- under the developer's own ANSWER_BASE, opt-in measurement
		switch err := os.Mkdir(filepath.Join(base, dir), 0o750); {
		case err == nil:
			fillVolume(tb, filepath.Join(base, dir), files, subDirs)
		case !errors.Is(err, fs.ErrExist):
			tb.Fatal(err)
		}
		fmt.Fprintf(&report, "#%d %d 0 1048576 00\n", i+1, i*7%1048576)
		fmt.Fprintf(&projects, "%d:%s\n", i+1, filepath.Join(base, dir))
		fmt.Fprintf(&projid, "pv_%d:%d\n", i, i+1)
		list.Items = append(list.Items, v1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pvc-%08x-1111-2222-3333-%012x", i, i),
				Annotations: map[string]string{annotationQuotaStatus: "applied"}},
			Spec: v1.PersistentVolumeSpec{
				Capacity:               v1.ResourceList{v1.ResourceStorage: resource.MustParse("1Gi")},
				ClaimRef:               &v1.ObjectReference{Namespace: fmt.Sprintf("ns%d", i%20), Name: fmt.Sprintf("claim-%d", i)},
				PersistentVolumeSource: v1.PersistentVolumeSource{NFS: &v1.NFSVolumeSource{Path: "/export/" + dir}},
			},
			Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
		})
	}
	mapped := mappedFiles{&fakeAgent{}, filepath.Join(tb.TempDir(), "projects"), filepath.Join(tb.TempDir(), "projid")}
	for path, data := range map[string][]byte{mapped.projects: projects.Bytes(), mapped.projid: projid.Bytes()} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			tb.Fatal(err)
		}
	}
	tb.Cleanup(quota.SetCommandRunnerForTesting(xfsVolumes{report.Bytes()}))
	srv := hooked(func(context.Context) (*v1.PersistentVolumeList, error) { return list, nil })
	srv.basePath, srv.agent = base, mapped
	return srv.routes()
}

// TestAnswerSizeCost prints what /api/quotas costs with 20,000 volumes: the
// real handler over that many directories, limits and PVs, with stubbed quota
// commands and a fake PV list. It does not measure a filesystem or a network.
//
//	ANSWER_BENCH=1 go test -count=1 -v -run TestAnswerSizeCost ./internal/ui/
//
// ANSWER_N is the number of volumes; see answerHandler for the others.
func TestAnswerSizeCost(t *testing.T) {
	if os.Getenv("ANSWER_BENCH") == "" {
		t.Skip("set ANSWER_BENCH=1 to measure")
	}
	n := envInt(t, "ANSWER_N", answerVolumes)
	h := answerHandler(t, n)

	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	get := func(accept string) ([]byte, time.Duration) {
		start := time.Now()
		w := serve(h, http.MethodGet, "/api/quotas", accept)
		took := time.Since(start)
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		return w.Body.Bytes(), took
	}
	get("") // lists the PVs and warms the caches
	t.Logf("%s/%s, %d CPUs, %s, %d volumes", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.Version(), n)
	for run := 1; run <= 5; run++ {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		plain, build := get("")
		runtime.ReadMemStats(&after)
		packed, both := get("gzip")
		line := fmt.Sprintf("run %d: build+encode %.0f ms, %d bytes | gzip answer %d bytes, whole request %.0f ms",
			run, ms(build), len(plain), len(packed), ms(both))
		line += fmt.Sprintf(" | %d bytes allocated in %d objects",
			after.TotalAlloc-before.TotalAlloc, after.Mallocs-before.Mallocs)
		for _, level := range []struct {
			name string
			at   int
		}{{"BestSpeed", gzip.BestSpeed}, {"Default", gzip.DefaultCompression}} {
			var out bytes.Buffer
			zw, err := gzip.NewWriterLevel(&out, level.at)
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, _ = zw.Write(plain)
			if err := zw.Close(); err != nil {
				t.Fatal(err)
			}
			line += fmt.Sprintf(" | %s alone %.0f ms, %d bytes", level.name, ms(time.Since(start)), out.Len())
		}
		t.Log(line)
	}
}

// BenchmarkQuotasAnswer is the same request without the client's encoding, for
// profiles and allocations per request.
//
//	ANSWER_BENCH=1 go test -run '^$' -bench QuotasAnswer -benchmem ./internal/ui/
func BenchmarkQuotasAnswer(b *testing.B) {
	if os.Getenv("ANSWER_BENCH") == "" {
		b.Skip("set ANSWER_BENCH=1 to measure")
	}
	h := answerHandler(b, envInt(b, "ANSWER_N", answerVolumes))
	serve(h, http.MethodGet, "/api/quotas", "") // lists the PVs and warms the caches
	b.ReportAllocs()
	for b.Loop() {
		if w := serve(h, http.MethodGet, "/api/quotas", ""); w.Code != http.StatusOK {
			b.Fatalf("status %d: %s", w.Code, w.Body)
		}
	}
}
