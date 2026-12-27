package cleanup

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// apiServer answers each PV list request with what respond returns for it,
// counting from 1; a nil list is a server error.
func apiServer(t *testing.T, respond func(n int, r *http.Request) *v1.PersistentVolumeList) *httptest.Server {
	t.Helper()
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		list := respond(n, r)
		if list == nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		list.TypeMeta = metav1.TypeMeta{Kind: "PersistentVolumeList", APIVersion: "v1"}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(list)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// goneOnDisk is a host with one unused agent project and its directory.
func goneOnDisk(t *testing.T, pvs ...v1.PersistentVolume) (hostLayout, entry, *quotaStub) {
	t.Helper()
	h := newHostLayout(t, pvs...)
	gone := h.agentEntry("pv_gone", "gone")
	h.write(t, gone)
	if err := os.Mkdir(gone.path, 0o755); err != nil {
		t.Fatal(err)
	}
	q := &quotaStub{fsType: "ext4", plain: "pv_gone -- 4 0 102400 1 0 0\n", report: "#" + gone.id + " -- 4 0 102400 1 0 0\n"}
	stubQuota(t, q)
	h.opts.DryRun = false
	return h, gone, q
}

func wantKept(t *testing.T, h hostLayout, e entry) {
	t.Helper()
	if !strings.Contains(readFile(t, h.opts.ProjectsFile), e.id+":"+e.path+"\n") ||
		!strings.Contains(readFile(t, h.opts.ProjidFile), e.name+":"+e.id+"\n") {
		t.Errorf("mapping lines of %s must remain: %q %q", e.name,
			readFile(t, h.opts.ProjectsFile), readFile(t, h.opts.ProjidFile))
	}
}

func TestCleanupRefusesEmptyPVList(t *testing.T) {
	h, gone, q := goneOnDisk(t)
	res, out, err := run(t, h.opts)
	if err == nil || len(q.liftedID) != 0 {
		t.Fatalf("err = %v, lifted %v; want a refusal\n%s", err, q.liftedID, out)
	}
	if res.OrphanedCount != 1 || !strings.Contains(out, "no PersistentVolumes") {
		t.Errorf("want the orphan listed and the reason printed:\n%s", out)
	}
	wantKept(t, h, gone)

	h.opts.DryRun = true
	if _, out, err = run(t, h.opts); err != nil || !strings.Contains(out, "would be refused") {
		t.Fatalf("dry run: err = %v\n%s", err, out)
	}
}

func TestCleanupFollowsContinueToken(t *testing.T) {
	h, gone, q := goneOnDisk(t)
	srv := apiServer(t, func(_ int, r *http.Request) *v1.PersistentVolumeList {
		if r.URL.Query().Get("continue") == "" {
			return &v1.PersistentVolumeList{ListMeta: metav1.ListMeta{Continue: "page2"}}
		}
		return &v1.PersistentVolumeList{Items: []v1.PersistentVolume{nfsPV("a", "/exports/gone")}}
	})
	h.opts.Kubeconfig = writeKubeconfig(t, srv.URL)
	res, out, err := run(t, h.opts)
	if err != nil || res.OrphanedCount != 0 || len(q.liftedID) != 0 {
		t.Fatalf("the PV on page 2 uses the directory: err = %v, lifted %v\n%s", err, q.liftedID, out)
	}
	wantKept(t, h, gone)
}

func TestCleanupRefusesAClusterThatIsNotThisExports(t *testing.T) {
	for label, pv := range map[string]v1.PersistentVolume{
		"other directories":       nfsPV("elsewhere", "/exports/elsewhere"),
		"unmatched server path":   nfsPV("elsewhere", "/other/elsewhere"),
		"the whole export itself": nfsPV("elsewhere", "/nowhere"),
	} {
		t.Run(label, func(t *testing.T) {
			h, gone, q := goneOnDisk(t, pv)
			_, out, err := run(t, h.opts)
			if err == nil || len(q.liftedID) != 0 || !strings.Contains(out, "none of the 1 listed") {
				t.Fatalf("err = %v, lifted %v; want a refusal\n%s", err, q.liftedID, out)
			}
			wantKept(t, h, gone)
		})
	}
}

func TestCleanupProceedsWhenOnlySomePVsMatch(t *testing.T) {
	h, gone, q := goneOnDisk(t, nfsPV("here", "/exports/here"), nfsPV("elsewhere", "/exports/elsewhere"))
	if err := os.Mkdir(h.base+"/here", 0o755); err != nil {
		t.Fatal(err)
	}
	res, out, err := run(t, h.opts)
	if err != nil || res.CleanedCount != 1 || len(q.liftedID) != 1 || q.liftedID[0] != gone.id {
		t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
	}
}

func TestCleanupRefusesAtTheRecheck(t *testing.T) {
	here := []v1.PersistentVolume{nfsPV("here", "/exports/here")}
	for label, second := range map[string]*v1.PersistentVolumeList{
		"list fails":        nil,
		"list became empty": {},
		"other cluster":     {Items: []v1.PersistentVolume{nfsPV("x", "/exports/x")}},
	} {
		t.Run(label, func(t *testing.T) {
			h, gone, q := goneOnDisk(t)
			if err := os.Mkdir(h.base+"/here", 0o755); err != nil {
				t.Fatal(err)
			}
			srv := apiServer(t, func(n int, _ *http.Request) *v1.PersistentVolumeList {
				if n == 1 {
					return &v1.PersistentVolumeList{Items: here}
				}
				return second
			})
			h.opts.Kubeconfig = writeKubeconfig(t, srv.URL)
			// With the override only the error handling stands in the way.
			h.opts.AllowEmptyPVList = second == nil
			res, out, err := run(t, h.opts)
			if err == nil || res.FailedCount != 1 || len(q.liftedID) != 0 {
				t.Fatalf("err = %v, result %+v, lifted %v\n%s", err, res, q.liftedID, out)
			}
			wantKept(t, h, gone)
		})
	}
}

func TestCleanupKeepsLinesUnlessTheLimitReadsAsCleared(t *testing.T) {
	for label, breakStub := range map[string]func(*quotaStub){
		"old limit still reported": func(q *quotaStub) { q.stuck = true },
		"read-back fails":          func(q *quotaStub) { q.readErr = errors.New("exit status 1") },
	} {
		t.Run(label, func(t *testing.T) {
			h, gone, q := goneOnDisk(t, nfsPV("gone-not", "/exports/here"))
			if err := os.Mkdir(h.base+"/here", 0o755); err != nil {
				t.Fatal(err)
			}
			breakStub(q)
			res, out, err := run(t, h.opts)
			if err == nil || res.FailedCount != 1 || res.CleanedCount != 0 {
				t.Fatalf("err = %v, result %+v\n%s", err, res, out)
			}
			wantKept(t, h, gone)
		})
	}
}

func TestCleanupListsAndRemovesAHalfRemovedProject(t *testing.T) {
	h := newHostLayout(t, nfsPV("here", "/exports/here"))
	if err := os.Mkdir(h.base+"/here", 0o755); err != nil {
		t.Fatal(err)
	}
	left := "pv_left:" + agentID("pv_left") + "\n"
	// Not leftovers: a PV derives the name, not agent-derived, a shared ID.
	keep := "pv_here:" + agentID("pv_here") + "\nweb:7\npv_odd:8\n" +
		"pv_two:" + agentID("pv_two") + "\nadmin:" + agentID("pv_two") + "\n"
	writeFile(t, h.opts.ProjectsFile, "")
	writeFile(t, h.opts.ProjidFile, left+keep)
	q := &quotaStub{fsType: "ext4"}
	stubQuota(t, q)

	res, out, err := run(t, h.opts)
	if err != nil || res.OrphanedCount != 1 || res.Orphans[0].ProjectName != "pv_left" {
		t.Fatalf("err = %v, result %+v\n%s", err, res, out)
	}
	h.opts.DryRun = false
	if res, out, err = run(t, h.opts); err != nil || res.CleanedCount != 1 {
		t.Fatalf("err = %v, result %+v\n%s", err, res, out)
	}
	if got := readFile(t, h.opts.ProjidFile); got != keep {
		t.Errorf("projid = %q, want %q", got, keep)
	}
}

func csiNoSharePV(driver string) v1.PersistentVolume {
	return v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-noshare"},
		Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{
			CSI: &v1.CSIPersistentVolumeSource{Driver: driver},
		}},
	}
}

func TestCleanupCSIVolumeWithoutShare(t *testing.T) {
	for label, tc := range map[string]struct {
		driver, flag string
		blocks       bool
	}{
		"configured provisioner":       {"example.com/nfs", "example.com/nfs", true},
		"csi-driver-nfs, default flag": {"nfs.csi.k8s.io", "", true},
		"csi-driver-nfs, another flag": {"nfs.csi.k8s.io", "example.com/nfs", true},
		"block storage does not block": {"ebs.csi.aws.com", "", false},
	} {
		t.Run(label, func(t *testing.T) {
			// "here" ties the cluster to this export.
			h, gone, q := goneOnDisk(t, csiNoSharePV(tc.driver), nfsPV("here", "/exports/here"))
			if err := os.Mkdir(h.base+"/here", 0o755); err != nil {
				t.Fatal(err)
			}
			h.opts.ProvisionerName = tc.flag
			res, out, err := run(t, h.opts)
			if err != nil || (len(q.liftedID) == 0) != tc.blocks {
				t.Fatalf("err = %v, lifted %v, want blocked %v\n%s", err, q.liftedID, tc.blocks, out)
			}
			if tc.blocks && !strings.Contains(skipReason(res, gone.id), "no share") {
				t.Errorf("skip reason = %q", skipReason(res, gone.id))
			}
		})
	}
}

func TestCleanupXFSReadBack(t *testing.T) {
	row := "#%s 0 0 102400 00 [--------]\n"
	for label, tc := range map[string]struct {
		report, state string
		removes       bool
	}{
		"cleared":                  {"", "Project quota state on /x (/dev/fake)\n  Enforcement: ON\n", true},
		"old limit":                {row, "Project quota state on /x (/dev/fake)\n  Enforcement: ON\n", false},
		"silent failure: no state": {"", "", false},
	} {
		t.Run(label, func(t *testing.T) {
			h, gone, _ := goneOnDisk(t)
			h.opts.AllowEmptyPVList = true
			report := tc.report
			if report != "" {
				report = fmt.Sprintf(report, gone.id)
			}
			t.Cleanup(quota.SetCommandRunnerForTesting(xfsStub{report: report, state: tc.state}))
			res, out, err := run(t, h.opts)
			if (err == nil) != tc.removes || (res.CleanedCount == 1) != tc.removes {
				t.Fatalf("err = %v, result %+v\n%s", err, res, out)
			}
			if !tc.removes {
				wantKept(t, h, gone)
			}
		})
	}
}

// xfsStub lifts without complaint and answers the reads after it.
type xfsStub struct{ report, state string }

func (x xfsStub) Run(name string, args ...string) ([]byte, error) {
	switch {
	case name == "df":
		return []byte("Filesystem Type 1K-blocks Used Available Use% Mounted on\n/dev/fake xfs 100 1 99 1% /data\n"), nil
	case slices.Contains(args, "state -p"):
		return []byte(x.state), nil
	case strings.Contains(strings.Join(args, " "), "report -p -b -n -L"):
		return []byte(x.report), nil
	}
	return nil, nil
}
