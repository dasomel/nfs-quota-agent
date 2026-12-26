package ui

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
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

// TestAnswerSizeCost prints what /api/quotas costs with 20,000 volumes: the
// real handler over that many directories, limits and PVs, with stubbed quota
// commands and a fake PV list. It does not measure a filesystem or a network.
//
//	ANSWER_BENCH=1 go test -count=1 -v -run TestAnswerSizeCost ./internal/ui/
func TestAnswerSizeCost(t *testing.T) {
	if os.Getenv("ANSWER_BENCH") == "" {
		t.Skip("set ANSWER_BENCH=1 to measure")
	}
	const n = 20000
	base := t.TempDir()
	var report, projects, projid bytes.Buffer
	list := &v1.PersistentVolumeList{}
	for i := range n {
		dir := fmt.Sprintf("ns%d-claim-%d", i%20, i)
		if err := os.Mkdir(filepath.Join(base, dir), 0o750); err != nil {
			t.Fatal(err)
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
	mapped := mappedFiles{&fakeAgent{}, filepath.Join(t.TempDir(), "projects"), filepath.Join(t.TempDir(), "projid")}
	for path, data := range map[string][]byte{mapped.projects: projects.Bytes(), mapped.projid: projid.Bytes()} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(quota.SetCommandRunnerForTesting(xfsVolumes{report.Bytes()}))
	srv := hooked(func(context.Context) (*v1.PersistentVolumeList, error) { return list, nil })
	srv.basePath, srv.agent = base, mapped
	h := srv.routes()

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
		plain, build := get("")
		packed, both := get("gzip")
		line := fmt.Sprintf("run %d: build+encode %.0f ms, %d bytes | gzip answer %d bytes, whole request %.0f ms",
			run, ms(build), len(plain), len(packed), ms(both))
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
