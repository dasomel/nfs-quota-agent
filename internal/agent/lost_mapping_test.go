package agent

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

const restoreLog = "Project mapping lost"

// mappedFixture is an agent that has applied a limit to each of its volumes.
type mappedFixture struct {
	a                *QuotaAgent
	runner           *fakeRunner
	client           *fake.Clientset
	paths            []string
	projects, projid string         // the content as applied
	state            *xfsQuotaState // XFS only
	logs             *bytes.Buffer
	auditPath        string
}

// newMappedFixture limits n volumes of an odd size, which XFS and ext4 floor.
func newMappedFixture(t *testing.T, fsType string, n int) *mappedFixture {
	t.Helper()
	runner := ext4HappyRunner()
	var state *xfsQuotaState
	if fsType == quota.FSTypeXFS {
		runner, state = xfsHappyRunnerWithState()
	}
	withFakeRunner(t, runner)

	logs := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	base := t.TempDir()
	f := &mappedFixture{runner: runner, state: state, logs: logs, auditPath: filepath.Join(t.TempDir(), "audit.log")}
	var objects []runtime.Object
	for i := range n {
		pv, path := brownfieldPV(t, base, fmt.Sprintf("pv-%d", i), 1_000_000, 0)
		objects = append(objects, pv)
		f.paths = append(f.paths, path)
	}
	f.client = fake.NewSimpleClientset(objects...)
	f.a = newTestAgentWithDirs(f.client, base, t.TempDir())
	f.a.fsType = fsType
	f.a.SetProcessAllNFS(true)
	logger, err := audit.NewLogger(audit.Config{Enabled: true, FilePath: f.auditPath, NodeName: "n", AgentID: "a"})
	if err != nil {
		t.Fatalf("audit logger: %v", err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	f.a.SetAuditLogger(logger)
	writeEmptyProjectMappings(t, f.a)
	f.sync(t)
	f.projects, f.projid = f.read(t, f.a.projectsFile), f.read(t, f.a.projidFile)
	if strings.Count(f.projects, "\n") != n || strings.Count(f.projid, "\n") != n {
		t.Fatalf("not applied: projects %q projid %q", f.projects, f.projid)
	}
	return f
}

func (f *mappedFixture) sync(t *testing.T) {
	t.Helper()
	if err := f.a.syncAllQuotas(context.Background()); err != nil {
		t.Fatalf("sync: %v", err)
	}
}

func (f *mappedFixture) read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func (f *mappedFixture) write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// applies counts the limit commands run so far.
func (f *mappedFixture) applies() int {
	n := 0
	for _, c := range f.runner.callsSnapshot() {
		if c.name == "setquota" || (c.name == "xfs_quota" && len(c.args) > 2 && strings.HasPrefix(c.args[2], "limit ")) {
			n++
		}
	}
	return n
}

func (f *mappedFixture) want(t *testing.T, applies, logged int) {
	t.Helper()
	if got := f.applies(); got != applies {
		t.Fatalf("limit commands = %d, want %d", got, applies)
	}
	if got := strings.Count(f.logs.String(), restoreLog); got != logged {
		t.Fatalf("logged %d times, want %d:\n%s", got, logged, f.logs.String())
	}
}

func (f *mappedFixture) wantRestored(t *testing.T) {
	t.Helper()
	if got := f.read(t, f.a.projectsFile); got != f.projects {
		t.Fatalf("projects = %q, want %q", got, f.projects)
	}
	if got := f.read(t, f.a.projidFile); got != f.projid {
		t.Fatalf("projid = %q, want %q", got, f.projid)
	}
	pv, err := f.client.CoreV1().PersistentVolumes().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pv.Items {
		if got := p.Annotations[AnnotationQuotaStatus]; got != QuotaStatusApplied {
			t.Fatalf("%s status = %q, want applied", p.Name, got)
		}
	}
}

func TestLostMappingIsAppliedAgain(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		for name, lose := range map[string]func(t *testing.T, f *mappedFixture){
			"projects line": func(t *testing.T, f *mappedFixture) { f.write(t, f.a.projectsFile, "") },
			"projid line":   func(t *testing.T, f *mappedFixture) { f.write(t, f.a.projidFile, "") },
			"both": func(t *testing.T, f *mappedFixture) {
				f.write(t, f.a.projectsFile, "")
				f.write(t, f.a.projidFile, "")
			},
		} {
			t.Run(fsType+"/"+name, func(t *testing.T) {
				f := newMappedFixture(t, fsType, 1)
				lose(t, f)
				f.sync(t)
				f.want(t, 1, 0)
				f.sync(t)
				f.want(t, 2, 1)
				f.wantRestored(t)
				for range 2 {
					f.sync(t)
				}
				f.want(t, 2, 1)
				entries := readAuditEntries(t, f.auditPath)
				if last := entries[len(entries)-1]; len(entries) != 2 || !last.Success ||
					last.EnforcedQuota != quota.ExpectedEnforcedBytes(fsType, 1_000_000) {
					t.Fatalf("audit = %+v, want one entry for each of the two applies", entries)
				}
			})
		}
	}
}

// The re-apply is a mutation and is not refused over what the volume holds.
func TestLostMappingKeptLimitIsNotAShrink(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	f.a.priorUsageFromDisk[f.paths[0]] = 2 * mib
	f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
	f.write(t, f.a.projectsFile, "")
	f.sync(t)
	f.sync(t)
	f.want(t, 2, 1)
	f.wantRestored(t)
}

func TestLostMappingSeenOnceIsLeft(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	for range 2 {
		f.write(t, f.a.projectsFile, "")
		f.sync(t)
		f.write(t, f.a.projectsFile, f.projects)
		f.sync(t)
	}
	f.want(t, 1, 0)
}

// The watch path takes an unchanged size from the cache.
func TestLostMappingIsNotCheckedByTheWatchPath(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	pvs, err := f.client.CoreV1().PersistentVolumes().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, f.a.projectsFile, "")
	for range 3 {
		if err := f.a.ensureQuota(context.Background(), &pvs.Items[0], 0); err != nil {
			t.Fatalf("ensureQuota: %v", err)
		}
	}
	f.want(t, 1, 0)
}

// An unreadable file neither counts nor resets.
func TestLostMappingUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	for _, name := range []string{"projects", "projid"} {
		t.Run(name, func(t *testing.T) {
			f := newMappedFixture(t, quota.FSTypeXFS, 1)
			unreadable := f.a.projectsFile
			if name == "projid" {
				unreadable = f.a.projidFile
			}
			chmod := func(mode os.FileMode) {
				if err := os.Chmod(unreadable, mode); err != nil {
					t.Fatal(err)
				}
			}
			f.write(t, f.a.projectsFile, "")
			chmod(0)
			f.sync(t)
			f.sync(t)
			chmod(0o644)
			f.sync(t)
			f.want(t, 1, 0) // the unreadable syncs did not count
			chmod(0)
			f.sync(t)
			chmod(0o644)
			f.sync(t)
			f.want(t, 2, 1) // nor reset the one before them
			f.wantRestored(t)
		})
	}
}

// A rewrite cut short is restored by the apply's own write, without a second
// line.
func TestLostMappingWithPendingRewrite(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	pending := filepath.Join(f.a.stateDir, "projects.pending")
	f.write(t, pending, f.projects)
	f.write(t, f.a.projectsFile, "")
	f.sync(t)
	f.sync(t)
	f.wantRestored(t)
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatalf("pending still there: %v", err)
	}
}

// Lines that give the path or the ID to something else are left to the
// conflict handling.
func TestLostMappingConflict(t *testing.T) {
	// The path's only line is another project's, named or not: the volume is
	// not limited under its own ID any more.
	t.Run("path under another ID", func(t *testing.T) {
		f := newMappedFixture(t, quota.FSTypeXFS, 1)
		projects, projid := "4343:"+f.paths[0]+"\n", "other_4343:4343\n"
		f.write(t, f.a.projectsFile, projects)
		f.write(t, f.a.projidFile, projid)
		f.sync(t)
		f.want(t, 1, 0)
		for range 5 {
			f.sync(t)
		}
		f.want(t, 1, 1)
		if f.read(t, f.a.projectsFile) != projects || f.read(t, f.a.projidFile) != projid {
			t.Fatal("overwritten")
		}
		f.wantConflict(t)
	})
	t.Run("path under another ID, own name line kept", func(t *testing.T) {
		f := newMappedFixture(t, quota.FSTypeXFS, 1)
		projects, projid := "4343:"+f.paths[0]+"\n", f.projid+"other_4343:4343\n"
		f.write(t, f.a.projectsFile, projects)
		f.write(t, f.a.projidFile, projid)
		for range 4 {
			f.sync(t)
		}
		f.want(t, 1, 1)
		if f.read(t, f.a.projectsFile) != projects || f.read(t, f.a.projidFile) != projid {
			t.Fatal("overwritten")
		}
		f.wantConflict(t)
	})
	t.Run("own name line lost beside another ID", func(t *testing.T) {
		f := newMappedFixture(t, quota.FSTypeXFS, 1)
		projects, projid := f.projects+"4343:"+f.paths[0]+"\n", "other_4343:4343\n"
		f.write(t, f.a.projectsFile, projects)
		f.write(t, f.a.projidFile, projid)
		for range 4 {
			f.sync(t)
		}
		f.want(t, 1, 1)
		if f.read(t, f.a.projectsFile) != projects || f.read(t, f.a.projidFile) != projid {
			t.Fatal("overwritten")
		}
		f.wantConflict(t)
	})
	t.Run("ID under another path", func(t *testing.T) {
		f := newMappedFixture(t, quota.FSTypeXFS, 1)
		id, _, _ := strings.Cut(f.projects, ":")
		projects := id + ":/srv/theirs\n"
		f.write(t, f.a.projectsFile, projects)
		// Refused and retried, but reported as lost only once.
		for range 6 {
			f.sync(t)
		}
		f.want(t, 1, 1)
		if f.read(t, f.a.projectsFile) != projects || f.read(t, f.a.projidFile) != f.projid {
			t.Fatal("overwritten")
		}
		f.wantConflict(t)
	})
}

// A collision moved the volume off its hash: the lost name is restored on the
// ID its directory has.
func TestLostMappingRestoresTheAppliedID(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	owner := f.a.quotaOwners["pv-0"]
	old := strconv.FormatUint(uint64(owner.projectID), 10)
	owner.projectID += 3
	f.a.quotaOwners["pv-0"] = owner
	moved := strconv.FormatUint(uint64(owner.projectID), 10)
	f.projects = strings.Replace(f.projects, old+":", moved+":", 1)
	f.projid = strings.Replace(f.projid, ":"+old, ":"+moved, 1)
	f.write(t, f.a.projectsFile, f.projects)
	f.write(t, f.a.projidFile, "")
	f.sync(t)
	f.sync(t)
	f.wantRestored(t)
}

func TestLostMappingOnStandby(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	marker := filepath.Join(t.TempDir(), "active")
	f.a.SetHAActiveFile(marker)
	f.write(t, f.a.projectsFile, "")
	f.sync(t) // strike while standby does not count
	f.sync(t)
	f.want(t, 1, 0)
	f.write(t, marker, "")
	f.sync(t)
	f.want(t, 1, 0)
	f.sync(t)
	f.want(t, 2, 1)

	// Becoming standby forgets the sync before.
	f.write(t, f.a.projectsFile, "")
	f.sync(t)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	f.write(t, marker, "")
	f.sync(t)
	f.want(t, 2, 1)
}

// With nothing lost a sync reads the two files the same number of times however
// many volumes there are, and runs no command per volume.
func TestLostMappingCheckCost(t *testing.T) {
	cost := func(n int) (reads uint64, commands int) {
		f := newMappedFixture(t, quota.FSTypeXFS, n)
		f.sync(t)
		hits, misses, _ := quota.GetMappingCacheStatsForTesting()
		calls := len(f.runner.callsSnapshot())
		f.sync(t)
		hits2, misses2, _ := quota.GetMappingCacheStatsForTesting()
		f.want(t, n, 0)
		return hits2 + misses2 - hits - misses, len(f.runner.callsSnapshot()) - calls
	}
	reads1, commands1 := cost(1)
	reads20, commands20 := cost(20)
	if reads1 != reads20 || commands1 != commands20 {
		t.Fatalf("1 volume: %d reads, %d commands; 20 volumes: %d reads, %d commands",
			reads1, commands1, reads20, commands20)
	}
}

// A nameless line that gives the applied ID to another path is not reused: the
// volume gets a free ID and the line stays.
func TestLostMappingOrphanedIDOfAnotherPath(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	id, _, _ := strings.Cut(f.projects, ":")
	theirs := id + ":/srv/theirs\n"
	f.write(t, f.a.projectsFile, theirs)
	f.write(t, f.a.projidFile, "")
	f.sync(t)
	f.sync(t)
	f.want(t, 2, 1)
	got := f.read(t, f.a.projectsFile)
	if !strings.HasPrefix(got, theirs) || !strings.HasSuffix(got, ":"+f.paths[0]+"\n") || strings.Count(got, "\n") != 2 {
		t.Fatalf("projects = %q", got)
	}
}

// wantConflict is the ordinary conflict outcome, on the first volume.
func (f *mappedFixture) wantConflict(t *testing.T) {
	t.Helper()
	status := f.pv(t, "pv-0").Annotations
	if status[AnnotationQuotaStatus] != QuotaStatusFailed || status[AnnotationQuotaStatusReason] != "EnforcementFailed" {
		t.Fatalf("status = %v, want failed with EnforcementFailed", status)
	}
	entries := readAuditEntries(t, f.auditPath)
	if last := entries[len(entries)-1]; last.Success || !strings.Contains(last.Error, "project identity conflict") {
		t.Fatalf("last audit entry = %+v, want the conflict", last)
	}
}

// Another project's line beside the right one takes nothing from the volume,
// whichever comes first.
func TestLostMappingSecondLineBesideTheRightOne(t *testing.T) {
	for name, order := range map[string]bool{"before": true, "after": false} {
		t.Run(name, func(t *testing.T) {
			f := newMappedFixture(t, quota.FSTypeXFS, 1)
			theirs := "4343:" + f.paths[0] + "\n"
			projects := f.projects + theirs
			if order {
				projects = theirs + f.projects
			}
			f.write(t, f.a.projectsFile, projects)
			f.write(t, f.a.projidFile, f.projid+"other_4343:4343\n")
			for range 4 {
				f.sync(t)
			}
			f.want(t, 1, 0)
		})
	}
}

// Without the ID it applied, any named line for the path counts.
func TestLostMappingWithoutKnownID(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	delete(f.a.quotaOwners, "pv-0")
	f.write(t, f.a.projectsFile, "4343:"+f.paths[0]+"\n")
	f.write(t, f.a.projidFile, "other_4343:4343\n")
	for range 4 {
		f.sync(t)
	}
	f.want(t, 1, 0)
}
