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

package agent

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

var guardBackends = []string{quota.FSTypeXFS, quota.FSTypeExt4, quota.FSTypeBtrfs}

// newGuardFixture lays out <root>/x/export as the base path, with real
// directories outside it for escaping PV paths to land on, and symlinks inside.
func newGuardFixture(t *testing.T, fsType, serverPath string) (*enforceFixture, func() int) {
	t.Helper()
	f := newEnforceFixture(t, fsType)
	commands := f.applyCalls
	if fsType == quota.FSTypeBtrfs {
		// Report back the limit that was set, for the read-back.
		var limits int
		var size, path string
		f.runner.fn = func(_ string, args ...string) ([]byte, error) {
			switch joined := strings.Join(args, " "); {
			case strings.HasPrefix(joined, "qgroup limit"):
				limits++
				size, path = args[2], args[3]
			case strings.HasPrefix(joined, "qgroup show -re") && path != "":
				return []byte("0/256 1 1 " + size + " none " + path + "\n"), nil
			}
			return nil, nil
		}
		commands = func() int { return limits }
	}
	root := t.TempDir()
	base := filepath.Join(root, "x", "export")
	for _, dir := range []string{
		filepath.Join(base, "ns", "pvc"), filepath.Join(base, "real", "pvc"), filepath.Join(base, "pvc-fb"),
		filepath.Join(root, "x", "etc"), filepath.Join(root, "etc", "cron.d"), filepath.Join(root, "outside", "pvc"),
		// Where cleaning some of the ".." paths lands: a quota would be set
		// on these if only the cleaned path were looked at.
		filepath.Join(base, "etc"), filepath.Join(base, "nfs"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "ns", "afile"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"leaflink": filepath.Join(root, "outside"), "mid": filepath.Join(root, "outside"),
		"inlink": "real", "dangling": filepath.Join(root, "nowhere"),
	} {
		if err := os.Symlink(target, filepath.Join(base, link)); err != nil {
			t.Fatal(err)
		}
	}
	f.a.nfsBasePath, f.a.quotaPath, f.a.nfsServerPath = base, base, serverPath
	return f, commands
}

func (f *enforceFixture) create(t *testing.T, pv *v1.PersistentVolume) *v1.PersistentVolume {
	t.Helper()
	created, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func csiPV(name string, attrs map[string]string) *v1.PersistentVolume {
	pv := newBoundPV(name, "", 1)
	pv.Spec.NFS = nil
	pv.Spec.CSI = &v1.CSIPersistentVolumeSource{Driver: "nfs.csi.k8s.io", VolumeHandle: name, VolumeAttributes: attrs}
	return pv
}

// assertUntouched fails if a command ran or a mapping file was written.
func assertUntouched(t *testing.T, f *enforceFixture) {
	t.Helper()
	if calls := f.runner.callsSnapshot(); len(calls) != 0 {
		t.Errorf("runner was called: %v", calls)
	}
	for _, file := range []string{f.a.projectsFile, f.a.projidFile} {
		if data, err := os.ReadFile(file); !os.IsNotExist(err) {
			t.Errorf("%s was written: %q (%v)", file, data, err)
		}
	}
}

func TestPathGuard_Refused(t *testing.T) {
	for _, server := range []string{"/data", "/srv/nfs/k8s"} {
		native := func(path string) *v1.PersistentVolume { return newBoundPV("bad", path, 1) }
		csi := func(share, key, subDir string) *v1.PersistentVolume {
			return csiPV("bad", map[string]string{"share": share, key: subDir})
		}
		cases := map[string]*v1.PersistentVolume{
			"dotdot sibling":           native(server + "/../etc"),
			"dotdot nested sibling":    native(server + "/a/../../etc"),
			"dotdot far":               native(server + "/../../etc/cron.d"),
			"dotdot parent":            native(server + "/.."),
			"dotdot to export root":    native(server + "/ns/.."),
			"dotdot staying inside":    native(server + "/real/../ns/pvc"),
			"export root":              native(server),
			"export root slash":        native(server + "/"),
			"slash fallback":           native("/"),
			"csi subDir dotdot":        csi(server, "subDir", ".."),
			"csi subdir dotdot":        csi(server, "subdir", "../etc"),
			"csi share dotdot":         csi(server+"/ns/..", "subDir", "ns"),
			"csi dotdot cleaned away":  csi(server, "subDir", "real/../ns/pvc"),
			"csi export root dot":      csi(server, "subDir", "."),
			"csi export root slash":    csi(server, "subDir", "/"),
			"symlinked leaf":           native(server + "/leaflink"),
			"symlinked intermediate":   native(server + "/mid/pvc"),
			"link back into export":    native(server + "/inlink/pvc"),
			"link leaf back in export": native(server + "/inlink"),
			"csi symlinked":            csi(server, "subDir", "mid/pvc"),
			"regular file leaf":        native(server + "/ns/afile"),
			"below a regular file":     native(server + "/ns/afile/x"),
		}
		for _, fsType := range guardBackends {
			for name, pv := range cases {
				t.Run(server+"/"+fsType+"/"+name, func(t *testing.T) {
					f, _ := newGuardFixture(t, fsType, server)
					created := f.create(t, pv.DeepCopy())

					err := f.a.ensureQuota(context.Background(), created, 0)
					if err == nil {
						t.Error("ensureQuota accepted the path")
					}
					assertUntouched(t, f)
					got := f.pv(t, "bad").Annotations
					if got[AnnotationQuotaStatus] != QuotaStatusFailed || got[AnnotationQuotaStatusReason] != "UnsafePath" {
						t.Errorf("annotations = %v, want failed/UnsafePath", got)
					}
					if len(f.rec.warnings) != 1 {
						t.Errorf("warning events = %d, want 1", len(f.rec.warnings))
					}
				})
			}
		}
	}
}

// The export stays the export however --nfs-base-path spells it.
func TestPathGuard_UnsafePathUncleanBase(t *testing.T) {
	for name, spell := range map[string]func(base string) string{
		"trailing slash": func(base string) string { return base + "/" },
		"double slash":   func(base string) string { return filepath.Dir(base) + "//" + filepath.Base(base) },
		"dot component":  func(base string) string { return filepath.Dir(base) + "/./" + filepath.Base(base) },
		"trailing dot":   func(base string) string { return base + "/." },
	} {
		for _, path := range []string{"/data", "/"} {
			t.Run(name+path, func(t *testing.T) {
				f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
				f.a.nfsBasePath = spell(f.a.nfsBasePath)
				pv := f.create(t, newBoundPV("bad", path, 1))
				if err := f.a.ensureQuota(context.Background(), pv, 0); !errors.Is(err, errUnsafePath) {
					t.Errorf("ensureQuota = %v, want errUnsafePath", err)
				}
				assertUntouched(t, f)
			})
		}
	}
}

// A path that cannot be read is refused, as a failure rather than a verdict.
func TestPathGuard_UnsafePathUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	parent := filepath.Join(f.a.nfsBasePath, "ns")
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	pv := f.create(t, newBoundPV("bad", "/data/ns/pvc", 1))

	err := f.a.ensureQuota(context.Background(), pv, 0)
	if !errors.Is(err, fs.ErrPermission) || errors.Is(err, errUnsafePath) {
		t.Errorf("ensureQuota = %v, want a permission error", err)
	}
	assertUntouched(t, f)
	f.statusOf(t, "bad", QuotaStatusFailed, v1alpha1.ReasonEnforcementFailed)
}

// swapForLink replaces dir with a link out of the export.
func swapForLink(t *testing.T, dir string) {
	t.Helper()
	if err := os.Rename(dir, dir+".bak"); err != nil {
		t.Error(err)
	}
	if err := os.Symlink(t.TempDir(), dir); err != nil {
		t.Error(err)
	}
}

// onMessage runs hook when msg is logged.
type onMessage struct {
	slog.Handler
	msg  string
	hook func()
}

func (h onMessage) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == h.msg {
		h.hook()
	}
	return nil
}

func captureDefaultLog(t *testing.T, h slog.Handler) {
	t.Helper()
	previous := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(previous) })
}

// The directory is swapped for a link after the first check, while the live
// limit is read: nothing may be applied to it.
func TestPathGuard_UnsafePathSwappedBeforeApply(t *testing.T) {
	f, commands := newGuardFixture(t, quota.FSTypeXFS, "/data")
	pv := f.create(t, newBoundPV("bad", "/data/ns/pvc", 1))
	inner, swapped := f.runner.fn, false
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if !swapped {
			swapped = true
			swapForLink(t, filepath.Join(f.a.nfsBasePath, "ns", "pvc"))
		}
		return inner(name, args...)
	}

	err := f.a.ensureQuotaWith(context.Background(), pv, 0, &policyAttempt{unknown: true})
	if !errors.Is(err, errUnsafePath) {
		t.Errorf("ensureQuota = %v, want errUnsafePath", err)
	}
	if n := commands(); n != 0 {
		t.Errorf("%d apply commands ran", n)
	}
	if mappings := f.mappings(t); strings.Contains(mappings, ":") {
		t.Errorf("mapping written:\n%s", mappings)
	}
	f.statusOf(t, "bad", QuotaStatusFailed, v1alpha1.ReasonUnsafePath)
	if len(f.rec.warnings) != 1 {
		t.Errorf("warning events = %d, want 1", len(f.rec.warnings))
	}
}

// The same around a takeover: before the mappings are rewritten, and again
// before the retried apply.
func TestPathGuard_UnsafePathSwappedDuringTakeover(t *testing.T) {
	setup := func(t *testing.T) (*enforceFixture, string) {
		f := newEnforceFixture(t, quota.FSTypeXFS)
		f.addPV(t, "pvc-1111", "ns/data", 2)
		f.sync(t)
		f.deletePV(t, "pvc-1111")
		f.sync(t)
		f.addPV(t, "pvc-2222", "ns/data", 2)
		return f, filepath.Join(f.a.nfsBasePath, "ns", "data")
	}
	check := func(t *testing.T, f *enforceFixture, applies int) {
		t.Helper()
		err := f.a.ensureQuota(context.Background(), f.pv(t, "pvc-2222"), 0)
		if !errors.Is(err, errUnsafePath) {
			t.Errorf("ensureQuota = %v, want errUnsafePath", err)
		}
		if n := f.applyCalls(); n != applies {
			t.Errorf("apply commands ran: %d -> %d", applies, n)
		}
		f.statusOf(t, "pvc-2222", QuotaStatusFailed, v1alpha1.ReasonUnsafePath)
	}
	t.Run("before the rewrite", func(t *testing.T) {
		f, dir := setup(t)
		before, applies := f.mappings(t), f.applyCalls()
		swapped := false
		f.client.PrependReactor("list", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
			if !swapped {
				swapped = true
				swapForLink(t, dir)
			}
			return false, nil, nil
		})
		check(t, f, applies)
		if f.mappings(t) != before {
			t.Errorf("mappings changed:\n%s", f.mappings(t))
		}
	})
	t.Run("before the retried apply", func(t *testing.T) {
		f, dir := setup(t)
		applies := f.applyCalls()
		captureDefaultLog(t, onMessage{slog.NewTextHandler(io.Discard, nil),
			"Taking over project mappings left by a deleted volume", func() { swapForLink(t, dir) }})
		check(t, f, applies)
		if got := f.mappings(t); strings.Contains(got, "pvc_2222") {
			t.Errorf("new mapping written:\n%s", got)
		}
	})
}

// The watch path does not retry a refused path: the periodic sync rechecks.
func TestPathGuard_UnsafePathIsNotRetried(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	pv := f.create(t, newBoundPV("bad", "/data", 1))
	rq := newPVReconcileQueue(f.a, 1)
	defer rq.shutdown(time.Second)
	rq.enqueue(pv, 0)
	key, _ := rq.queue.Get()
	rq.process(context.Background(), key)

	if n := rq.rateLimiter.NumRequeues(key); n != 0 {
		t.Errorf("requeues = %d, want none", n)
	}
	if total, errs, _ := f.a.ReconcileStats(); total != 1 || errs != 1 {
		t.Errorf("reconciles = %d, errors = %d, want 1 and 1", total, errs)
	}
}

func TestPathGuard_UnsafePathLoggedOnce(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("bad", "/data", 1))
	var logs strings.Builder
	captureDefaultLog(t, slog.NewTextHandler(&logs, nil))
	f.sync(t)
	f.sync(t)

	if n := strings.Count(logs.String(), "PV path refused"); n != 1 {
		t.Errorf("refusal logged %d times, want 1:\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "Failed to ensure quota") {
		t.Errorf("sync logged the refusal again:\n%s", logs.String())
	}
}

// A refused PV says nothing about another PV's limit on the same directory.
func TestPathGuard_UnsafePathKeepsAnotherPVsEntry(t *testing.T) {
	f, commands := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("good", "/data/ns/pvc", 1))
	f.sync(t)
	applied := commands()
	bad := f.create(t, newBoundPV("bad", "/data/real/../ns/pvc", 1))
	if err := f.a.ensureQuota(context.Background(), bad, 0); !errors.Is(err, errUnsafePath) {
		t.Fatalf("ensureQuota = %v, want errUnsafePath", err)
	}
	f.sync(t)
	if n := commands(); n != applied {
		t.Errorf("the other PV's limit was applied again: %d -> %d", applied, n)
	}
}

// A PV warns again once it was accepted, or gone, in between.
func TestPathGuard_UnsafePathWarnsAgain(t *testing.T) {
	t.Run("after an accepted pass", func(t *testing.T) {
		f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
		f.create(t, newBoundPV("pv1", "/data/ns/pvc", 1))
		dir := filepath.Join(f.a.nfsBasePath, "ns", "pvc")
		swapForLink(t, dir)
		f.sync(t)
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir+".bak", dir); err != nil {
			t.Fatal(err)
		}
		f.sync(t)
		swapForLink(t, dir)
		f.sync(t)
		if len(f.rec.warnings) != 2 {
			t.Errorf("warnings = %v, want two", f.rec.warnings)
		}
	})
	t.Run("after the PV was pruned", func(t *testing.T) {
		f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
		f.create(t, newBoundPV("bad", "/data", 1))
		f.sync(t)
		f.deletePV(t, "bad")
		f.sync(t)
		f.create(t, newBoundPV("bad", "/data", 1))
		f.sync(t)
		if len(f.rec.warnings) != 2 {
			t.Errorf("warnings = %v, want two", f.rec.warnings)
		}
	})
}

// A directory that is not there is skipped without a status, as before: the PV
// is usually another node's. A dangling link counts as not there.
func TestPathGuard_MissingDirectoryIsSkippedSilently(t *testing.T) {
	for _, path := range []string{"/data/elsewhere", "/data/../missing", "/data/dangling", "/data/dangling/pvc",
		"/data-other/y", "/dataX"} {
		t.Run(path, func(t *testing.T) {
			f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
			// Where the old string-prefix match put these two.
			for _, dir := range []string{"-other/y", "X"} {
				if err := os.MkdirAll(filepath.Join(f.a.nfsBasePath, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			pv := f.create(t, newBoundPV("other", path, 1))
			if err := f.a.ensureQuota(context.Background(), pv, 0); err != nil {
				t.Errorf("ensureQuota = %v, want nil", err)
			}
			assertUntouched(t, f)
			if got := f.status(t, "other"); got != "" {
				t.Errorf("status = %q, want none", got)
			}
		})
	}
}

func TestPathGuard_Applied(t *testing.T) {
	for _, server := range []string{"/data", "/srv/nfs/k8s"} {
		cases := map[string]struct {
			pv   *v1.PersistentVolume
			want string
		}{
			"nested":            {newBoundPV("good", server+"/ns/pvc", 1), "ns/pvc"},
			"trailing slash":    {newBoundPV("good", server+"/ns/pvc/", 1), "ns/pvc"},
			"basename fallback": {newBoundPV("good", "/elsewhere/pvc-fb", 1), "pvc-fb"},
			"sibling prefix":    {newBoundPV("good", server+"-other/pvc-fb", 1), "pvc-fb"},
			"csi":               {csiPV("good", map[string]string{"share": server, "subDir": "ns/pvc"}), "ns/pvc"},
		}
		for _, fsType := range guardBackends {
			for name, tc := range cases {
				t.Run(server+"/"+fsType+"/"+name, func(t *testing.T) {
					f, commands := newGuardFixture(t, fsType, server)
					pv := f.create(t, tc.pv.DeepCopy())
					if err := f.a.ensureQuota(context.Background(), pv, 0); err != nil {
						t.Fatalf("ensureQuota: %v", err)
					}
					if got := f.status(t, "good"); got != QuotaStatusApplied {
						t.Errorf("status = %q, want applied", got)
					}
					if commands() == 0 {
						t.Error("no apply command ran")
					}
					want := filepath.Join(f.a.nfsBasePath, tc.want)
					if _, ok := f.a.appliedQuotas[want]; !ok {
						t.Errorf("applied paths = %v, want %s", f.a.appliedQuotas, want)
					}
				})
			}
		}
	}
}

// The base path itself may be a symlink: only what is below it is checked.
func TestPathGuard_SymlinkedBaseIsApplied(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	link := filepath.Join(t.TempDir(), "export")
	if err := os.Symlink(f.a.nfsBasePath, link); err != nil {
		t.Fatal(err)
	}
	f.a.nfsBasePath, f.a.quotaPath = link+"/", link
	pv := f.create(t, newBoundPV("good", "/data/ns/pvc", 1))
	if err := f.a.ensureQuota(context.Background(), pv, 0); err != nil {
		t.Fatalf("ensureQuota: %v", err)
	}
}

// Repeated passes neither run anything nor repeat the status write and Event,
// and a later PV with a good path is applied.
func TestPathGuard_SyncRefusesOnceThenAppliesCorrectedPV(t *testing.T) {
	f, commands := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("bad", "/data", 1))
	f.sync(t)
	updates := f.pvUpdates()
	f.sync(t)
	f.sync(t)
	if got := f.pvUpdates(); got != updates {
		t.Errorf("status rewritten: %d -> %d", updates, got)
	}
	if len(f.rec.warnings) != 1 {
		t.Errorf("warnings = %v, want one", f.rec.warnings)
	}
	if n := commands(); n != 0 {
		t.Errorf("%d apply commands ran", n)
	}

	if err := f.client.CoreV1().PersistentVolumes().Delete(context.Background(), "bad", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	f.create(t, newBoundPV("bad", "/data/ns/pvc", 1))
	f.sync(t)
	if got := f.status(t, "bad"); got != QuotaStatusApplied {
		t.Errorf("status of the corrected PV = %q, want applied", got)
	}
}

// A directory swapped for a link after the apply is refused; once it is a
// directory again the limit is applied again, not just reported.
func TestPathGuard_DirectorySwappedForLink(t *testing.T) {
	f, commands := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("pv1", "/data/ns/pvc", 1))
	f.sync(t)
	applied := commands()

	dir := filepath.Join(f.a.nfsBasePath, "ns", "pvc")
	if err := os.Rename(dir, dir+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+".bak", dir); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	if got := f.status(t, "pv1"); got != QuotaStatusFailed {
		t.Errorf("status = %q, want failed", got)
	}
	if n := commands(); n != applied {
		t.Errorf("commands ran on a linked path: %d -> %d", applied, n)
	}

	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".bak", dir); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	if got := f.status(t, "pv1"); got != QuotaStatusApplied {
		t.Errorf("status = %q, want applied", got)
	}
	if n := commands(); n <= applied {
		t.Errorf("limit not applied again: %d commands", n)
	}
}
