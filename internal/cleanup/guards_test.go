package cleanup

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	v1 "k8s.io/api/core/v1"
)

func TestCleanupCountsPVsOfEveryPhase(t *testing.T) {
	for _, phase := range []v1.PersistentVolumePhase{v1.VolumePending, v1.VolumeAvailable, v1.VolumeReleased, v1.VolumeFailed} {
		t.Run(string(phase), func(t *testing.T) {
			pv := nfsPV("a", "/exports/gone")
			pv.Status.Phase = phase
			h, gone, q := goneOnDisk(t, pv)
			res, out, err := run(t, h.opts)
			if err != nil || res.OrphanedCount != 0 || len(q.liftedID) != 0 {
				t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
			}
			wantKept(t, h, gone)
		})
	}
}

func TestCleanupAsksBeforeRemoving(t *testing.T) {
	for answer, removes := range map[string]bool{"": false, "\n": false, "n\n": false, "yess\n": false, "y\n": true, " YES \n": true} {
		t.Run(answer, func(t *testing.T) {
			h, _, q := goneOnDisk(t)
			h.opts.AllowEmptyPVList, h.opts.Force = true, false
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.WriteString(answer); err != nil {
				t.Fatal(err)
			}
			_ = w.Close()
			old := os.Stdin
			os.Stdin = r
			defer func() { os.Stdin = old }()
			_, out, err := run(t, h.opts)
			if err != nil || (len(q.liftedID) == 1) != removes {
				t.Fatalf("answer %q: err = %v, lifted %v\n%s", answer, err, q.liftedID, out)
			}
		})
	}
}

func TestCleanupNeverFollowsSymlinks(t *testing.T) {
	// A PV reached through a link: where its data is cannot be told, so
	// nothing is removed.
	t.Run("PV path", func(t *testing.T) {
		h, gone, q := goneOnDisk(t, nfsPV("a", "/exports/link/data"), nfsPV("here", "/exports/here"))
		for _, err := range []error{os.Mkdir(filepath.Join(h.base, "here"), 0o755), os.Symlink(gone.path, filepath.Join(h.base, "link"))} {
			if err != nil {
				t.Fatal(err)
			}
		}
		res, out, err := run(t, h.opts)
		if err != nil || res.OrphanedCount != 0 || len(q.liftedID) != 0 {
			t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
		}
	})
	t.Run("candidate path", func(t *testing.T) {
		h, gone, q := goneOnDisk(t)
		h.opts.AllowEmptyPVList = true
		for _, err := range []error{os.Remove(gone.path), os.Symlink(t.TempDir(), gone.path)} {
			if err != nil {
				t.Fatal(err)
			}
		}
		res, out, err := run(t, h.opts)
		if err != nil || res.OrphanedCount != 0 || len(q.liftedID) != 0 {
			t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
		}
	})
}

func TestCleanupSkipsAMappingChangedAfterListing(t *testing.T) {
	for label, change := range map[string]func(e entry) (string, string){
		"path": func(e entry) (string, string) { return e.id + ":" + e.path + "2\n", e.name + ":" + e.id + "\n" },
		"name": func(e entry) (string, string) { return e.id + ":" + e.path + "\n", "web:" + e.id + "\n" },
	} {
		t.Run(label, func(t *testing.T) {
			h, gone, q := goneOnDisk(t)
			h.opts.AllowEmptyPVList = true
			projects, projid := change(gone)
			srv := apiServer(t, func(n int, _ *http.Request) *v1.PersistentVolumeList {
				if n == 2 {
					writeFile(t, h.opts.ProjectsFile, projects)
					writeFile(t, h.opts.ProjidFile, projid)
				}
				return &v1.PersistentVolumeList{}
			})
			h.opts.Kubeconfig = writeKubeconfig(t, srv.URL)
			res, out, err := run(t, h.opts)
			if err != nil || len(q.liftedID) != 0 || skipReason(res, gone.id) != "mapping changed since it was listed" {
				t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
			}
		})
	}
}

func TestCleanupReportsAFailedLineRemoval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	h, gone, q := goneOnDisk(t)
	h.opts.AllowEmptyPVList = true
	// The rewrite is in place, so a read-only file fails it.
	if err := os.Chmod(h.opts.ProjectsFile, 0o400); err != nil {
		t.Fatal(err)
	}
	res, out, err := run(t, h.opts)
	if err == nil || res.FailedCount != 1 || res.CleanedCount != 0 || !slices.Equal(q.liftedID, []string{gone.id}) {
		t.Fatalf("err = %v, result %+v, lifted %v\n%s", err, res, q.liftedID, out)
	}
	wantKept(t, h, gone)
}

// A sibling that only starts with the same characters is outside the base path.
func TestCleanupContainmentIsByPathComponent(t *testing.T) {
	h, _, q := goneOnDisk(t)
	h.opts.AllowEmptyPVList = true
	sibling := entry{agentID("pv_sib"), "pv_sib", h.base + "-other/dir"}
	h.write(t, sibling)
	res, out, err := run(t, h.opts)
	if err != nil || len(q.liftedID) != 0 || skipReason(res, sibling.id) == "" {
		t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
	}
}
