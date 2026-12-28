package cleanup

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
)

// record writes the agent's settings file into a new state directory and
// returns that directory.
func record(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "agent-settings.json"), content)
	return dir
}

func recordOf(base, server, provisioner string) string {
	data, _ := json.Marshal(map[string]any{
		"version": 1, "nfsBasePath": base, "nfsServerPath": server, "provisionerName": provisioner,
	})
	return string(data)
}

func boundPV(name, path string) v1.PersistentVolume {
	pv := nfsPV(name, path)
	pv.Status.Phase = v1.VolumeBound
	return pv
}

// restoredPV is a Released volume restored with its annotations at a new path,
// which the agent never applies, and the project it had at its old path.
func restoredPV(t *testing.T, h *hostLayout) (v1.PersistentVolume, entry) {
	t.Helper()
	pv := nfsPV("restored", "/exports/new")
	pv.Status.Phase = v1.VolumeReleased
	pv.Annotations = map[string]string{quotaStatusAnnotation: quotaStatusApplied}
	return pv, h.agentEntry("pv_restored", "old")
}

// d12Host is a host with a live Bound volume, the restored volume phase and one
// unused project.
func d12Host(t *testing.T, phase v1.PersistentVolumePhase) (hostLayout, entry, *quotaStub) {
	t.Helper()
	h := hostLayout{}
	restored, old := restoredPV(t, &h)
	restored.Status.Phase = phase
	h, gone, q := goneOnDisk(t, boundPV("here", "/exports/here"), restored)
	old.path = filepath.Join(h.base, "old")
	if err := os.Mkdir(filepath.Join(h.base, "here"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.write(t, gone, old)
	return h, gone, q
}

func TestCleanupIgnoresAVolumeThatIsNotBoundOnceTheRecordConfirmsTheFlags(t *testing.T) {
	h, gone, q := d12Host(t, v1.VolumeReleased)
	h.opts.StateDir = record(t, recordOf(h.base, "/exports", DefaultProvisionerName))
	res, out, err := run(t, h.opts)
	if err != nil || res.CleanedCount != 1 || len(q.liftedID) != 1 || q.liftedID[0] != gone.id {
		t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
	}
}

// Without the flags, the recorded values are the ones used.
func TestCleanupTakesTheRecordedValues(t *testing.T) {
	h, gone, q := goneOnDisk(t, boundPV("here", "/exports/here"))
	if err := os.Mkdir(filepath.Join(h.base, "here"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.opts.StateDir = record(t, recordOf(h.base, "/exports", DefaultProvisionerName))
	h.opts.BasePath, h.opts.NfsServerPath = "/data", "/data"
	h.opts.PathGiven = false
	res, out, err := run(t, h.opts)
	if err != nil || res.CleanedCount != 1 || len(q.liftedID) != 1 || q.liftedID[0] != gone.id {
		t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
	}
	for _, want := range []string{"Path: " + h.base + " (from the agent's settings)", "NFS server path: /exports (from the agent's settings)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// Every way the flags and the record can meet, on one host with a live volume
// and one unused project.
func TestCleanupFlagsAgainstTheRecord(t *testing.T) {
	type flags struct {
		path, server, provisioner string // "" leaves the flag out
		allowEmpty                bool
	}
	const other = "example.com/other"
	good := func(base string) string { return recordOf(base, "/exports", DefaultProvisionerName) }
	all := flags{path: "BASE", server: "/exports", provisioner: DefaultProvisionerName}
	cases := []struct {
		name   string
		record func(base string) string // nil writes none
		flags  flags
		// refusal is a part of the reason a live run is refused with, "" if the
		// unused project is removed.
		refusal string
	}{
		{"recorded, no flags", good, flags{}, ""},
		{"recorded, equal flags", good, all, ""},
		{"recorded, equal once cleaned", good, flags{path: "BASE/", server: "/exports/"}, ""},
		{"recorded, another --path", good, flags{path: "BASE/sub"}, `--path is "BASE/sub" but the agent recorded "BASE"`},
		{"recorded, another --nfs-server-path", good, flags{server: "/data"}, `--nfs-server-path is "/data" but the agent recorded "/exports"`},
		{"recorded, another --provisioner-name", good, flags{provisioner: other}, `--provisioner-name is "example.com/other" but the agent recorded`},
		{"override does not help", good, flags{server: "/data", allowEmpty: true}, "--nfs-server-path is"},
		{"unknown extra field", func(base string) string {
			return strings.Replace(good(base), "{", `{"later":{"a":1},`, 1)
		}, flags{}, ""},
		{"no record, --path given", nil, flags{path: "BASE", server: "/exports"}, ""},
		{"no record, no --path", nil, flags{server: "/exports"}, "--path was not given"},
		{"malformed", func(string) string { return "{" }, all, "cannot use the agent's recorded settings"},
		{"empty file", func(string) string { return "" }, all, "cannot use the agent's recorded settings"},
		{"unknown version", func(base string) string {
			return strings.Replace(good(base), `"version":1`, `"version":2`, 1)
		}, all, "unknown format version 2"},
		{"relative path", func(string) string { return recordOf("export", "/exports", "p") }, all, "not a clean absolute path"},
		{"unclean path", func(base string) string { return recordOf(base+"/../x", "/exports", "p") }, all, "not a clean absolute path"},
		{"unclean server path", func(base string) string { return recordOf(base, "/exports/", "p") }, all, "not a clean absolute path"},
		{"no provisioner", func(base string) string { return recordOf(base, "/exports", "") }, all, "provisionerName is empty"},
	}
	for _, c := range cases {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dry=%v", c.name, dryRun), func(t *testing.T) {
				h, gone, q := goneOnDisk(t, boundPV("here", "/exports/here"))
				if err := os.Mkdir(filepath.Join(h.base, "here"), 0o755); err != nil {
					t.Fatal(err)
				}
				h.opts.StateDir = t.TempDir()
				if c.record != nil {
					h.opts.StateDir = record(t, c.record(h.base))
				}
				at := func(s string) string { return strings.ReplaceAll(s, "BASE", h.base) }
				o := &h.opts
				o.BasePath, o.NfsServerPath, o.ProvisionerName = "/data", "/data", DefaultProvisionerName
				o.PathGiven, o.NfsServerPathGiven, o.ProvisionerNameGiven = c.flags.path != "", c.flags.server != "", c.flags.provisioner != ""
				if o.PathGiven {
					o.BasePath = at(c.flags.path)
				}
				if o.NfsServerPathGiven {
					o.NfsServerPath = c.flags.server
				}
				if o.ProvisionerNameGiven {
					o.ProvisionerName = c.flags.provisioner
				}
				o.AllowEmptyPVList, o.DryRun = c.flags.allowEmpty, dryRun

				_, out, err := run(t, h.opts)

				want := at(c.refusal)
				// A wrong --path or a default one may not even lead to the mappings'
				// directories; the reason must be said all the same.
				switch {
				case want == "":
					if err != nil || strings.Contains(out, "REFUSED") {
						t.Fatalf("err = %v\n%s", err, out)
					}
				case dryRun:
					if err != nil || !strings.Contains(out, "REFUSED: ") || !strings.Contains(out, want) {
						t.Fatalf("err = %v, want REFUSED %q\n%s", err, want, out)
					}
				default:
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("err = %v, want %q\n%s", err, want, out)
					}
				}
				if removed := want == "" && !dryRun; removed != (len(q.liftedID) == 1) {
					t.Errorf("lifted %v\n%s", q.liftedID, out)
				} else if !removed {
					wantKept(t, h, gone)
				}
			})
		}
	}
}

func TestCleanupCannotReadTheRecord(t *testing.T) {
	h, gone, q := goneOnDisk(t, boundPV("here", "/exports/here"))
	h.opts.StateDir = t.TempDir()
	// A directory in the file's place cannot be read, by root either.
	if err := os.Mkdir(filepath.Join(h.opts.StateDir, "agent-settings.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, out, err := run(t, h.opts)
	if err == nil || !strings.Contains(err.Error(), "cannot use the agent's recorded settings") || len(q.liftedID) != 0 {
		t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
	}
	wantKept(t, h, gone)
}

// Only the confirmation of the record drops a volume that is not Bound from the
// contradiction check.
func TestCleanupContradictionAndTheRecord(t *testing.T) {
	cases := []struct {
		name            string
		phase           v1.PersistentVolumePhase
		record, removed bool
		refusal         string
	}{
		{"Released, confirmed", v1.VolumeReleased, true, true, ""},
		{"Available, confirmed", v1.VolumeAvailable, true, true, ""},
		{"Released, no record", v1.VolumeReleased, false, false, "check both flags"},
		{"Bound, confirmed", v1.VolumeBound, true, false, "check both flags"},
		{"Bound, no record", v1.VolumeBound, false, false, "check both flags"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, gone, q := d12Host(t, c.phase)
			if c.record {
				h.opts.StateDir = record(t, recordOf(h.base, "/exports", DefaultProvisionerName))
			}
			_, out, err := run(t, h.opts)
			if c.removed != (len(q.liftedID) == 1) || c.removed != (err == nil) ||
				!c.removed && !strings.Contains(err.Error(), c.refusal) {
				t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
			}
			if !c.removed {
				wantKept(t, h, gone)
			}
		})
	}
}

// The record is read again before each removal.
func TestCleanupRechecksTheRecord(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, file, base string){
		"other values": func(t *testing.T, file, base string) {
			writeFile(t, file, recordOf(base, "/other", DefaultProvisionerName))
		},
		"gone": func(t *testing.T, file, _ string) {
			if err := os.Remove(file); err != nil {
				t.Error(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, gone, q := goneOnDisk(t)
			if err := os.Mkdir(filepath.Join(h.base, "here"), 0o755); err != nil {
				t.Fatal(err)
			}
			h.opts.StateDir = record(t, recordOf(h.base, "/exports", DefaultProvisionerName))
			file := filepath.Join(h.opts.StateDir, "agent-settings.json")
			srv := apiServer(t, func(n int, _ *http.Request) *v1.PersistentVolumeList {
				if n == 2 {
					change(t, file, h.base)
				}
				return &v1.PersistentVolumeList{Items: []v1.PersistentVolume{boundPV("here", "/exports/here")}}
			})
			h.opts.Kubeconfig = writeKubeconfig(t, srv.URL)
			res, out, err := run(t, h.opts)
			if err == nil || res.FailedCount != 1 || len(q.liftedID) != 0 {
				t.Fatalf("err = %v, result %+v, lifted %v\n%s", err, res, q.liftedID, out)
			}
			wantKept(t, h, gone)
		})
	}
}

// A PV that D16 discounts says nothing for D6 either: a restore or staging
// cluster holding a restored copy of one volume must not pass for this export's.
func TestCleanupDiscountedVolumeDoesNotProveTheCluster(t *testing.T) {
	// restored is the discounted volume; its project name is in the files.
	restored := func(phase v1.PersistentVolumePhase, path string) v1.PersistentVolume {
		pv := nfsPV("restored", path)
		pv.Status.Phase = phase
		pv.Annotations = map[string]string{quotaStatusAnnotation: quotaStatusApplied}
		return pv
	}
	cases := []struct {
		name string
		pv   v1.PersistentVolume
		// dir is a directory under the base path the discounted PV maps to.
		dir string
	}{
		{"by project name, Released", restored(v1.VolumeReleased, "/exports/new"), ""},
		{"by project name, Available", restored(v1.VolumeAvailable, "/exports/new"), ""},
		{"by directory", restored(v1.VolumeReleased, "/exports/new"), "new"},
	}
	for _, c := range cases {
		for _, dryRun := range []bool{false, true} {
			for _, allowEmpty := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/dry=%v/allow=%v", c.name, dryRun, allowEmpty), func(t *testing.T) {
					h, gone, q := goneOnDisk(t, c.pv)
					old := h.agentEntry("pv_restored", "old")
					h.write(t, gone, old)
					if c.dir != "" {
						if err := os.Mkdir(filepath.Join(h.base, c.dir), 0o755); err != nil {
							t.Fatal(err)
						}
					}
					h.opts.StateDir = record(t, recordOf(h.base, "/exports", DefaultProvisionerName))
					h.opts.DryRun, h.opts.AllowEmptyPVList = dryRun, allowEmpty
					_, out, err := run(t, h.opts)
					const why = "none of the 1 listed PersistentVolumes"
					switch {
					case allowEmpty:
						if err != nil || strings.Contains(out, "REFUSED") || dryRun != (len(q.liftedID) == 0) {
							t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
						}
						return
					case dryRun:
						if err != nil || !strings.Contains(out, "REFUSED: ") || !strings.Contains(out, why) {
							t.Fatalf("err = %v\n%s", err, out)
						}
					default:
						if err == nil || !strings.Contains(err.Error(), why) {
							t.Fatalf("err = %v\n%s", err, out)
						}
					}
					if len(q.liftedID) != 0 {
						t.Errorf("lifted %v\n%s", q.liftedID, out)
					}
					wantKept(t, h, gone)
					wantKept(t, h, old)
				})
			}
		}
	}
}

// A PV that is not Bound and does not contradict the flags still shows that this
// is the export's cluster.
func TestCleanupVolumeThatIsNotBoundStillProvesTheCluster(t *testing.T) {
	restored := nfsPV("restored", "/exports/new")
	restored.Status.Phase = v1.VolumeReleased
	restored.Annotations = map[string]string{quotaStatusAnnotation: quotaStatusApplied}
	here := nfsPV("here", "/exports/here")
	here.Status.Phase = v1.VolumeReleased
	h, gone, q := goneOnDisk(t, restored, here)
	h.write(t, gone, h.agentEntry("pv_restored", "old"))
	if err := os.Mkdir(filepath.Join(h.base, "here"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.opts.StateDir = record(t, recordOf(h.base, "/exports", DefaultProvisionerName))
	_, out, err := run(t, h.opts)
	if err != nil || !slices.Contains(q.liftedID, gone.id) {
		t.Fatalf("err = %v, lifted %v\n%s", err, q.liftedID, out)
	}
}

// The check right before each removal discounts the same PVs.
func TestCleanupRecheckDoesNotCountADiscountedVolume(t *testing.T) {
	restored := nfsPV("restored", "/exports/new")
	restored.Status.Phase = v1.VolumeReleased
	restored.Annotations = map[string]string{quotaStatusAnnotation: quotaStatusApplied}
	h, gone, q := goneOnDisk(t)
	h.write(t, gone, h.agentEntry("pv_restored", "old"))
	h.opts.StateDir = record(t, recordOf(h.base, "/exports", DefaultProvisionerName))
	if err := os.Mkdir(filepath.Join(h.base, "here"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := apiServer(t, func(n int, _ *http.Request) *v1.PersistentVolumeList {
		if n == 1 {
			return &v1.PersistentVolumeList{Items: []v1.PersistentVolume{boundPV("here", "/exports/here"), restored}}
		}
		return &v1.PersistentVolumeList{Items: []v1.PersistentVolume{restored}}
	})
	h.opts.Kubeconfig = writeKubeconfig(t, srv.URL)
	res, out, err := run(t, h.opts)
	if err == nil || res.FailedCount == 0 || len(q.liftedID) != 0 || !strings.Contains(out, "none of the 1 listed") {
		t.Fatalf("err = %v, result %+v, lifted %v\n%s", err, res, q.liftedID, out)
	}
	wantKept(t, h, gone)
}
