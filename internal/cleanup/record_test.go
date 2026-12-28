package cleanup

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
		"appeared": func(t *testing.T, file, base string) {
			writeFile(t, file, recordOf(base, "/exports", DefaultProvisionerName))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, gone, q := goneOnDisk(t)
			if err := os.Mkdir(filepath.Join(h.base, "here"), 0o755); err != nil {
				t.Fatal(err)
			}
			h.opts.StateDir = t.TempDir()
			file := filepath.Join(h.opts.StateDir, "agent-settings.json")
			if name != "appeared" {
				writeFile(t, file, recordOf(h.base, "/exports", DefaultProvisionerName))
			}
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

// misplacedPV is a volume restored with its annotations at a new path, and the
// project it had at its old path.
func misplacedPV(phase v1.PersistentVolumePhase) v1.PersistentVolume {
	pv := nfsPV("restored", "/exports/new")
	pv.Status.Phase = phase
	pv.Annotations = map[string]string{quotaStatusAnnotation: quotaStatusApplied}
	return pv
}

// misplacedHost is a host with one unused project, the old project of the
// misplaced volume and a directory for a volume "here".
func misplacedHost(t *testing.T, pvs ...v1.PersistentVolume) (hostLayout, entry, entry, *quotaStub) {
	t.Helper()
	h, gone, q := goneOnDisk(t, pvs...)
	old := h.agentEntry("pv_restored", "old")
	h.write(t, gone, old)
	if err := os.Mkdir(filepath.Join(h.base, "here"), 0o755); err != nil {
		t.Fatal(err)
	}
	return h, gone, old, q
}

// An applied PV recorded at another path refuses the run whatever its phase and
// the record say, and whatever other volumes match; removing the annotation is
// the way on.
func TestCleanupMisplacedAppliedVolume(t *testing.T) {
	const hint = "kubectl annotate pv restored nfs.io/quota-status-"
	for _, phase := range []v1.PersistentVolumePhase{v1.VolumeBound, v1.VolumeReleased, v1.VolumeAvailable} {
		for _, recorded := range []bool{false, true} {
			for _, other := range []bool{false, true} {
				for _, allowEmpty := range []bool{false, true} {
					for _, dryRun := range []bool{false, true} {
						name := fmt.Sprintf("%s/record=%v/other=%v/allow=%v/dry=%v", phase, recorded, other, allowEmpty, dryRun)
						t.Run(name, func(t *testing.T) {
							pvs := []v1.PersistentVolume{misplacedPV(phase)}
							if other {
								pvs = append(pvs, boundPV("here", "/exports/here"))
							}
							h, gone, old, q := misplacedHost(t, pvs...)
							if recorded {
								h.opts.StateDir = record(t, recordOf(h.base, "/exports", DefaultProvisionerName))
							}
							h.opts.AllowEmptyPVList, h.opts.DryRun = allowEmpty, dryRun
							_, out, err := run(t, h.opts)
							said := out
							if !dryRun {
								if err == nil {
									t.Fatalf("not refused\n%s", out)
								}
								said = err.Error()
							}
							if !strings.Contains(out, "REFUSED: ") || !strings.Contains(said, "check both flags") {
								t.Fatalf("err = %v\n%s", err, out)
							}
							if got := strings.Contains(said, hint); got != (phase != v1.VolumeBound) {
								t.Errorf("annotation hint given: %v\n%s", got, said)
							}
							if len(q.liftedID) != 0 {
								t.Errorf("lifted %v\n%s", q.liftedID, out)
							}
							wantKept(t, h, gone)
							wantKept(t, h, old)

							delete(pvs[0].Annotations, quotaStatusAnnotation)
							h.opts.Kubeconfig = newHostLayout(t, pvs...).opts.Kubeconfig
							_, out, err = run(t, h.opts)
							if err != nil || strings.Contains(out, "REFUSED") || dryRun != (len(q.liftedID) == 0) {
								t.Fatalf("without the annotation: err = %v, lifted %v\n%s", err, q.liftedID, out)
							}
						})
					}
				}
			}
		}
	}
}

// The check right before each removal refuses as well.
func TestCleanupRechecksForAMisplacedVolume(t *testing.T) {
	for _, recorded := range []bool{false, true} {
		for _, allowEmpty := range []bool{false, true} {
			t.Run(fmt.Sprintf("record=%v/allow=%v", recorded, allowEmpty), func(t *testing.T) {
				h, gone, _, q := misplacedHost(t)
				if recorded {
					h.opts.StateDir = record(t, recordOf(h.base, "/exports", DefaultProvisionerName))
				}
				h.opts.AllowEmptyPVList = allowEmpty
				srv := apiServer(t, func(n int, _ *http.Request) *v1.PersistentVolumeList {
					items := []v1.PersistentVolume{boundPV("here", "/exports/here")}
					if n > 1 {
						items = append(items, misplacedPV(v1.VolumeReleased))
					}
					return &v1.PersistentVolumeList{Items: items}
				})
				h.opts.Kubeconfig = writeKubeconfig(t, srv.URL)
				res, out, err := run(t, h.opts)
				if err == nil || res.FailedCount == 0 || len(q.liftedID) != 0 || !strings.Contains(out, "check both flags") {
					t.Fatalf("err = %v, result %+v, lifted %v\n%s", err, res, q.liftedID, out)
				}
				wantKept(t, h, gone)
			})
		}
	}
}
