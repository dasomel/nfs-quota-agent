package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/quotapolicy"
)

const writtenBackLog = "Project mapping lost"

// The limits of the fixture's 1 MB volumes and of a 500 kB request, in KiB
// steps as XFS holds them.
const (
	inForce = int64(976 * 1024)
	smaller = int64(488 * 1024)
)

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
	// tags and tagErr stand in for the kernel: the project ID each directory
	// carries.
	tags   map[string]uint32
	tagErr error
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
	f.tags = tagsOf(t, f.a)
	t.Cleanup(quota.SetProjectIDReaderForTesting(func(path string) (uint32, error) { return f.tags[path], f.tagErr }))
	return f
}

// tagsOf is what each directory carries once the projects file's limits are
// applied.
func tagsOf(t *testing.T, a *QuotaAgent) map[string]uint32 {
	t.Helper()
	data, err := os.ReadFile(a.projectsFile)
	if err != nil {
		t.Fatal(err)
	}
	tags := map[string]uint32{}
	quota.ForEachMappingLine(data, func(id, path string) bool {
		tag, err := strconv.ParseUint(id, 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		tags[path] = uint32(tag)
		return true
	})
	return tags
}

// taggedAsApplied stands in for the kernel after h's first sync.
func taggedAsApplied(t *testing.T, a *QuotaAgent) {
	t.Helper()
	tags := tagsOf(t, a)
	t.Cleanup(quota.SetProjectIDReaderForTesting(func(path string) (uint32, error) { return tags[path], nil }))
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
	if got := strings.Count(f.logs.String(), writtenBackLog); got != logged {
		t.Fatalf("logged %d times, want %d:\n%s", got, logged, f.logs.String())
	}
}

func (f *mappedFixture) wantWrittenBack(t *testing.T) {
	t.Helper()
	if got := f.read(t, f.a.projectsFile); got != f.projects {
		t.Fatalf("projects = %q, want %q", got, f.projects)
	}
	if got := f.read(t, f.a.projidFile); got != f.projid {
		t.Fatalf("projid = %q, want %q", got, f.projid)
	}
}

func (f *mappedFixture) wantFiles(t *testing.T, projects, projid string) {
	t.Helper()
	if gotProjects, gotProjid := f.read(t, f.a.projectsFile), f.read(t, f.a.projidFile); gotProjects != projects || gotProjid != projid {
		t.Fatalf("projects = %q, projid = %q; want %q, %q", gotProjects, gotProjid, projects, projid)
	}
}

func (f *mappedFixture) pv(t *testing.T, name string) *v1.PersistentVolume {
	t.Helper()
	pv, err := f.client.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return pv
}

func (f *mappedFixture) wantStatus(t *testing.T, status, reason string) {
	t.Helper()
	got := f.pv(t, "pv-0").Annotations
	if got[AnnotationQuotaStatus] != status || got[AnnotationQuotaStatusReason] != reason {
		t.Fatalf("status = %v, want %s %s", got, status, reason)
	}
}

// limitsKiB is the hard limits set since the fixture's first skip applies.
func (f *mappedFixture) limitsKiB(skip int) string {
	var limits []string
	for _, c := range f.runner.callsSnapshot() {
		if c.name == "xfs_quota" && len(c.args) > 2 && strings.HasPrefix(c.args[2], "limit ") {
			for _, field := range strings.Fields(c.args[2]) {
				if kb, ok := strings.CutPrefix(field, "bhard="); ok {
					limits = append(limits, kb)
				}
			}
		}
	}
	return strings.Join(limits[skip:], " ")
}

// mutations counts the commands that change the filesystem or its quota.
func (f *mappedFixture) mutations() int {
	n := 0
	for _, c := range f.runner.callsSnapshot() {
		switch {
		case c.name == "setquota", c.name == "chattr":
			n++
		case c.name == "xfs_quota" && len(c.args) > 2 &&
			(strings.HasPrefix(c.args[2], "limit ") || strings.HasPrefix(c.args[2], "project ")):
			n++
		}
	}
	return n
}

func (f *mappedFixture) projectID(t *testing.T) string {
	t.Helper()
	id, _, ok := strings.Cut(f.projects, ":")
	if !ok {
		t.Fatalf("projects = %q", f.projects)
	}
	return id
}

var losses = map[string]func(t *testing.T, f *mappedFixture){
	"projects line": func(t *testing.T, f *mappedFixture) { f.write(t, f.a.projectsFile, "") },
	"projid line":   func(t *testing.T, f *mappedFixture) { f.write(t, f.a.projidFile, "") },
	"both": func(t *testing.T, f *mappedFixture) {
		f.write(t, f.a.projectsFile, "")
		f.write(t, f.a.projidFile, "")
	},
}

// With an unchanged size the lines come back in the second sync, and nothing
// else happens: no command, audit entry, PV write or Event.
func TestLostMappingLinesAreWrittenBack(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		for name, lose := range losses {
			t.Run(fsType+"/"+name, func(t *testing.T) {
				f := newMappedFixture(t, fsType, 1)
				rec := events.NewFake(30 * time.Second)
				f.a.SetEventRecorder(rec)
				mutations, actions, entry := f.mutations(), len(f.client.Actions()), f.a.appliedQuotas[f.paths[0]]
				lose(t, f)
				lost := [2]string{f.read(t, f.a.projectsFile), f.read(t, f.a.projidFile)}
				f.sync(t)
				f.wantFiles(t, lost[0], lost[1])
				f.sync(t)
				f.wantWrittenBack(t)
				for range 2 {
					f.sync(t)
				}
				f.want(t, 1, 1)
				if got := f.mutations(); got != mutations {
					t.Fatalf("mutating commands = %d, want %d", got, mutations)
				}
				for _, action := range f.client.Actions()[actions:] {
					if verb := action.GetVerb(); verb != "list" && verb != "get" && verb != "watch" {
						t.Fatalf("wrote to the API: %v", action)
					}
				}
				if got := f.a.appliedQuotas[f.paths[0]]; got != entry {
					t.Fatalf("entry = %+v, want %+v", got, entry)
				}
				if got := len(readAuditEntries(t, f.auditPath)); got != 1 {
					t.Fatalf("audit entries = %d, want the first apply's only", got)
				}
				if got := rec.Count("pv-0", events.QuotaApplied); got != 0 {
					t.Fatalf("QuotaApplied events = %d", got)
				}
			})
		}
	}
}

// shrinkLost asks for 500 kB of a 1 MB volume holding used bytes, whose lines
// are then lost.
func shrinkLost(t *testing.T, used int64, lose string) *mappedFixture {
	t.Helper()
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
	f.state.setUsedBytes(used)
	setCapacity(t, f.a, "pv-0", 500_000)
	losses[lose](t, f)
	return f
}

// The first sync refuses as for any path without a row. The second writes the
// lines back and judges the request, in the same pass, by what the kernel
// counts.
func TestLostMappingShrink(t *testing.T) {
	for _, lose := range []string{"projects line", "both"} {
		t.Run(lose+"/covered", func(t *testing.T) {
			f := shrinkLost(t, 100*1024, lose)
			f.sync(t)
			err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0)
			if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "no row in the quota report") ||
				!strings.Contains(err.Error(), "full sync writes it back") {
				t.Fatalf("err = %v, want refused over the missing row", err)
			}
			if got := f.limitsKiB(1); got != "" {
				t.Fatalf("limits set in the first sync: %q", got)
			}
			f.sync(t)
			if got := f.limitsKiB(1); got != "488k" {
				t.Fatalf("limits = %q, want only the requested one", got)
			}
			f.wantWrittenBack(t)
			f.wantStatus(t, QuotaStatusApplied, "")
		})
		t.Run(lose+"/not covered", func(t *testing.T) {
			f := shrinkLost(t, 800*1024, lose)
			f.sync(t)
			f.sync(t)
			f.wantWrittenBack(t)
			err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0)
			if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "below current usage 800.0 KiB") {
				t.Fatalf("err = %v, want refused over the kernel's figure", err)
			}
			if got := f.limitsKiB(1); got != "" {
				t.Fatalf("limits = %q", got)
			}
			f.wantStatus(t, QuotaStatusFailed, "UnsafeShrinkRejected")
		})
	}
}

// XFS still reports the row when only the name line is gone, so the first sync
// applies a covered shrink, on the same ID.
func TestLostMappingShrinkWithoutNameLine(t *testing.T) {
	f := shrinkLost(t, 100*1024, "projid line")
	f.sync(t)
	if got := f.limitsKiB(1); got != "488k" {
		t.Fatalf("limits = %q", got)
	}
	f.wantWrittenBack(t)
}

// A limit raised by hand in the kernel is not lowered to the one this process
// remembers, whether the request is unchanged or below what the volume holds.
func TestLostMappingKeepsARaisedKernelLimit(t *testing.T) {
	const raised = int64(2 * mib)
	for _, size := range []int64{1_000_000, 500_000} {
		for lose := range losses {
			t.Run(fmt.Sprintf("%s/%d", lose, size), func(t *testing.T) {
				f := newMappedFixture(t, quota.FSTypeXFS, 1)
				id := f.projectID(t)
				f.state.applied[id] = raised
				f.state.setUsedBytes(3 * mib / 2)
				setCapacity(t, f.a, "pv-0", size)
				mutations := f.mutations()
				losses[lose](t, f)
				for range 4 {
					f.sync(t)
				}
				f.wantWrittenBack(t)
				if got := f.mutations(); got != mutations {
					t.Fatalf("mutating commands = %d, want %d: %q", got, mutations, f.limitsKiB(1))
				}
				if got := f.state.applied[id]; got != raised {
					t.Fatalf("kernel limit = %d, want %d", got, raised)
				}
			})
		}
	}
}

// The pass's report was read before the lines came back, for another volume.
func TestLostMappingShrinkReadsUsageAgain(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 2)
	f.state.setUsedBytes(200 * 1024)
	setCapacity(t, f.a, "pv-0", 100_000) // reads the report first, and is refused
	setCapacity(t, f.a, "pv-1", 500_000)
	first, _, _ := strings.Cut(f.projects, "\n") // pv-0's: applied first
	if !strings.HasSuffix(first, f.paths[0]) {
		t.Fatalf("projects = %q", f.projects)
	}
	f.write(t, f.a.projectsFile, first+"\n")
	f.sync(t)
	f.sync(t)
	if got := f.a.appliedQuotas[f.paths[1]].enforcedBytes; got != smaller {
		t.Fatalf("enforced = %d, want %d", got, smaller)
	}
}

// A grow is an ordinary apply, also before the second sync, when only the name
// line is gone and the ID would count as orphaned.
func TestLostMappingGrow(t *testing.T) {
	for lose := range losses {
		for _, after := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/in sync %d", lose, after), func(t *testing.T) {
				f := newMappedFixture(t, quota.FSTypeXFS, 1)
				losses[lose](t, f)
				if after == 2 {
					f.sync(t)
				}
				setCapacity(t, f.a, "pv-0", 2_000_000)
				f.sync(t)
				f.wantWrittenBack(t)
				f.wantStatus(t, QuotaStatusApplied, "")
				if got := f.limitsKiB(1); got != "1953k" {
					t.Fatalf("limits = %q, want one of 1953k", got)
				}
			})
		}
	}
	t.Run("watch path", func(t *testing.T) {
		f := newMappedFixture(t, quota.FSTypeXFS, 1)
		f.write(t, f.a.projidFile, "")
		f.sync(t)
		setCapacity(t, f.a, "pv-0", 2_000_000)
		if err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0); err != nil {
			t.Fatalf("ensureQuota: %v", err)
		}
		f.wantWrittenBack(t)
	})
}

// A collision moved the volume off its hash: the lost name is written back on
// the ID its directory has, and a later apply keeps it.
func TestLostMappingWritesTheAppliedID(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	owner := f.a.quotaOwners["pv-0"]
	old := f.projectID(t)
	owner.projectID += 3
	f.a.quotaOwners["pv-0"] = owner
	moved := strconv.FormatUint(uint64(owner.projectID), 10)
	f.projects = strings.Replace(f.projects, old+":", moved+":", 1)
	f.projid = strings.Replace(f.projid, ":"+old, ":"+moved, 1)
	f.write(t, f.a.projectsFile, f.projects)
	f.write(t, f.a.projidFile, "")
	f.tags[f.paths[0]] = owner.projectID
	f.sync(t)
	f.sync(t)
	f.wantWrittenBack(t)
	if got := f.a.knownProjectIDs[owner.projectID]; got != owner.project {
		t.Fatalf("knownProjectIDs[%d] = %q, want %q", owner.projectID, got, owner.project)
	}
}

// The ID is not noted as this project's over another name, or when the projects
// file gives it to another path only.
func TestLostMappingIDNotTakenBack(t *testing.T) {
	for name, tc := range map[string]struct{ projects, projid, want string }{
		"another name":        {projid: "theirs:%s\n", want: "theirs"},
		"nameless other path": {projects: "%s:/srv/theirs\n", want: orphanedProjectIDSentinel},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMappedFixture(t, quota.FSTypeXFS, 1)
			id := f.projectID(t)
			projects, projid := f.projects, ""
			if tc.projects != "" {
				projects = fmt.Sprintf(tc.projects, id)
			}
			if tc.projid != "" {
				projid = fmt.Sprintf(tc.projid, id)
			}
			f.write(t, f.a.projectsFile, projects)
			f.write(t, f.a.projidFile, projid)
			c := f.a.beginMappingCheck()
			f.a.knownProjectIDs = f.a.loadExistingProjectIDs()
			f.a.markOrphanedProjectIDsAsTaken(f.a.knownProjectIDs)
			f.a.checkMapping(c, f.pv(t, "pv-0"), f.paths[0], &passUsageSnapshot{}, false)
			if got := f.a.knownProjectIDs[f.a.quotaOwners["pv-0"].projectID]; got != tc.want {
				t.Fatalf("known = %q, want %q", got, tc.want)
			}
		})
	}
}

// A directory that does not carry the project gets no line, whatever its inode:
// recreated (also on the old inode number), tagged by hand, or not readable. No
// command runs for it, the PV stays as main leaves it, and it is warned once.
func TestLostMappingUntaggedDirectory(t *testing.T) {
	for lose := range losses {
		for name, replace := range map[string]func(t *testing.T, f *mappedFixture){
			"recreated": func(t *testing.T, f *mappedFixture) {
				recreate(t, f.paths[0], 100)
				f.tags[f.paths[0]] = 0
			},
			"same inode, no tag": func(_ *testing.T, f *mappedFixture) { f.tags[f.paths[0]] = 0 },
			"another tag":        func(_ *testing.T, f *mappedFixture) { f.tags[f.paths[0]] = 4343 },
			"tag unreadable":     func(_ *testing.T, f *mappedFixture) { f.tagErr = errors.New("inappropriate ioctl") },
		} {
			t.Run(lose+"/"+name, func(t *testing.T) {
				f := newMappedFixture(t, quota.FSTypeXFS, 1)
				replace(t, f)
				losses[lose](t, f)
				lost := [2]string{f.read(t, f.a.projectsFile), f.read(t, f.a.projidFile)}
				mutations := f.mutations()
				f.sync(t)
				if strings.Contains(f.logs.String(), writtenBackLog) {
					t.Fatalf("warned in the first sync:\n%s", f.logs.String())
				}
				for range 3 {
					f.sync(t)
				}
				f.wantFiles(t, lost[0], lost[1])
				f.want(t, 1, 1)
				if got := f.mutations(); got != mutations {
					t.Fatalf("mutating commands = %d, want %d", got, mutations)
				}
				f.wantStatus(t, QuotaStatusApplied, "")
			})
		}
	}
}

// A directory that lost its tag is under no limit: the smaller one is set, on
// the volume's ID, and its lines are written (D52).
func TestLostMappingUntaggedDirectoryShrink(t *testing.T) {
	f := shrinkLost(t, 0, "projects line")
	f.tags[f.paths[0]] = 0
	for range 3 {
		f.sync(t)
	}
	f.wantFiles(t, f.projects, f.projid)
	f.wantStatus(t, QuotaStatusApplied, "")
	if got := f.limitsKiB(1); got != "488k" {
		t.Fatalf("limits = %q", got)
	}
}

// The two syncs are two syncs of the same PV.
func TestLostMappingTwoSyncsOfTheSamePV(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	f.a.mappingMissing = map[string]missingLine{f.paths[0]: {pv: "pv-before"}}
	f.write(t, f.a.projectsFile, "")
	f.sync(t)
	f.wantFiles(t, "", f.projid)
}

// Only the PV object that was limited, on its path and under its project name,
// has lines written, and only while the entry is still its own.
func TestLostMappingOwnerOnly(t *testing.T) {
	for name, change := range map[string]func(f *mappedFixture, owner *quotaOwner, entry *appliedQuota){
		"no owner":           nil,
		"another PV object":  func(_ *mappedFixture, o *quotaOwner, _ *appliedQuota) { o.uid = "uid-old" },
		"another path":       func(_ *mappedFixture, o *quotaOwner, _ *appliedQuota) { o.path += "-old" },
		"another name":       func(_ *mappedFixture, o *quotaOwner, _ *appliedQuota) { o.project = "renamed" },
		"another PV's entry": func(_ *mappedFixture, _ *quotaOwner, e *appliedQuota) { e.pvName = "" },
		"no entry":           func(f *mappedFixture, _ *quotaOwner, _ *appliedQuota) { delete(f.a.appliedQuotas, f.paths[0]) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newMappedFixture(t, quota.FSTypeXFS, 1)
			pv := f.pv(t, "pv-0")
			owner, entry := f.a.quotaOwners["pv-0"], f.a.appliedQuotas[f.paths[0]]
			if change == nil {
				delete(f.a.quotaOwners, "pv-0")
			} else {
				change(f, &owner, &entry)
				f.a.quotaOwners["pv-0"] = owner
				if _, ok := f.a.appliedQuotas[f.paths[0]]; ok {
					f.a.appliedQuotas[f.paths[0]] = entry
				}
			}
			losses["both"](t, f)
			for range 3 {
				c := f.a.beginMappingCheck()
				f.a.checkMapping(c, pv, f.paths[0], &passUsageSnapshot{}, false)
				f.a.finishMappingCheck(c)
			}
			f.wantFiles(t, "", "")
		})
	}
}

// A PV asking for another project name is applied under it, as without a loss.
func TestLostMappingRenamedProject(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	losses["both"](t, f)
	pv := f.pv(t, "pv-0")
	pv.Annotations[AnnotationProjectName] = "renamed"
	if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.sync(t)
	}
	if got := f.read(t, f.a.projidFile); !strings.HasPrefix(got, "renamed:") || strings.Count(got, "\n") != 1 {
		t.Fatalf("projid = %q", got)
	}
}

func TestLostMappingSeenOnceIsLeft(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	for range 2 {
		f.write(t, f.a.projectsFile, "")
		f.sync(t)
		f.wantFiles(t, "", f.projid)
		f.write(t, f.a.projectsFile, f.projects)
		f.sync(t)
	}
	f.want(t, 1, 0)
}

func TestLostMappingIsNotCheckedByTheWatchPath(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	f.write(t, f.a.projectsFile, "")
	for range 3 {
		if err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0); err != nil {
			t.Fatalf("ensureQuota: %v", err)
		}
	}
	f.wantFiles(t, "", f.projid)
}

// btrfs has no mapping files.
func TestLostMappingNotOnBtrfs(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	f.a.fsType = quota.FSTypeBtrfs
	if f.a.beginMappingCheck() != nil {
		t.Fatal("checked")
	}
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
			f.wantFiles(t, "", f.projid) // the unreadable syncs did not count
			chmod(0)
			f.sync(t)
			chmod(0o644)
			f.sync(t)
			f.wantWrittenBack(t) // nor reset the one before them
		})
	}
}

// A held lock is waited for and warned about once per sync, however many
// volumes lost their lines, and all are tried again by the very next one;
// nothing is applied and the PVs keep their status.
func TestLostMappingLockHeld(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 3)
	shortLockTimeout(t)
	f.write(t, f.a.projectsFile, "")
	f.sync(t)
	release := holdMappingLock(t, f.a)
	f.sync(t)
	f.sync(t)
	f.wantFiles(t, "", f.projid)
	f.want(t, 3, 0)
	f.wantStatus(t, QuotaStatusApplied, "")
	if got := strings.Count(f.logs.String(), "Failed to write back a lost project mapping"); got != 2 {
		t.Fatalf("warned %d times, want 2", got)
	}
	release()
	f.sync(t)
	f.wantWrittenBack(t)
}

// A rewrite cut short is restored by the write itself, without a second line.
func TestLostMappingWithPendingRewrite(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	pending := filepath.Join(f.a.stateDir, "projects.pending")
	f.write(t, pending, f.projects)
	f.write(t, f.a.projectsFile, "")
	f.sync(t)
	f.sync(t)
	f.wantWrittenBack(t)
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatalf("pending still there: %v", err)
	}
}

// Lines giving the path or the ID to something else are not overwritten. The
// PV stays as it is, one warning and one Event tell, again only when the
// conflict changed or came back, and repairing the file is enough.
func TestLostMappingConflict(t *testing.T) {
	cases := map[string]func(f *mappedFixture, id string) (projects, projid string){
		"path under an unnamed ID": func(f *mappedFixture, _ string) (string, string) {
			return "4343:" + f.paths[0] + "\n", f.projid
		},
		"path under a named ID": func(f *mappedFixture, _ string) (string, string) {
			return "4343:" + f.paths[0] + "\n", f.projid + "other_4343:4343\n"
		},
		"own name line lost beside another ID": func(f *mappedFixture, _ string) (string, string) {
			return f.projects + "4343:" + f.paths[0] + "\n", "other_4343:4343\n"
		},
		"ID under another path": func(f *mappedFixture, id string) (string, string) {
			return id + ":/srv/theirs\n", f.projid
		},
		"ID also under another path": func(f *mappedFixture, id string) (string, string) {
			return f.projects + id + ":/srv/theirs\n", f.projid
		},
	}
	for name, spoil := range cases {
		for repair, fix := range map[string]func(t *testing.T, f *mappedFixture){
			"lines restored by hand": func(t *testing.T, f *mappedFixture) {
				f.write(t, f.a.projectsFile, f.projects)
				f.write(t, f.a.projidFile, f.projid)
			},
			"foreign lines removed": func(t *testing.T, f *mappedFixture) {
				f.write(t, f.a.projectsFile, "")
				f.write(t, f.a.projidFile, "")
			},
		} {
			t.Run(name+"/"+repair, func(t *testing.T) {
				f := newMappedFixture(t, quota.FSTypeXFS, 1)
				rec := events.NewFake(30 * time.Second)
				f.a.SetEventRecorder(rec)
				projects, projid := spoil(f, f.projectID(t))
				f.write(t, f.a.projectsFile, projects)
				f.write(t, f.a.projidFile, projid)
				mutations := f.mutations()
				for range 4 {
					f.sync(t)
				}
				f.wantFiles(t, projects, projid)
				f.want(t, 1, 1)
				f.wantStatus(t, QuotaStatusApplied, "")
				if got := f.mutations(); got != mutations {
					t.Fatalf("mutating commands = %d, want %d", got, mutations)
				}
				if got := rec.Count("pv-0", events.QuotaDrifted); got != 1 {
					t.Fatalf("Events = %d, want 1", got)
				}
				fix(t, f)
				f.sync(t)
				f.sync(t)
				f.wantWrittenBack(t)
				f.wantStatus(t, QuotaStatusApplied, "")
			})
		}
	}
}

func TestLostMappingConflictWarnedAgain(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	conflict := func(lines string) {
		f.write(t, f.a.projectsFile, lines)
		for range 3 {
			f.sync(t)
		}
	}
	conflict("4343:" + f.paths[0] + "\n")
	f.want(t, 1, 1)
	conflict("4444:" + f.paths[0] + "\n") // the same kind of trouble
	f.want(t, 1, 1)
	conflict(f.projects) // gone
	conflict("4444:" + f.paths[0] + "\n")
	f.want(t, 1, 2)
}

// Which of several conflicting lines the error names follows map order.
func TestLostMappingSeveralConflictsWarnedOnce(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	f.write(t, f.a.projectsFile, "4343:"+f.paths[0]+"\n4444:"+f.paths[0]+"\n4545:"+f.paths[0]+"\n")
	for range 30 {
		f.sync(t)
	}
	f.want(t, 1, 1)
}

// A sync that cannot read the policy neither ends the episode nor restarts the
// two-sync count.
func TestLostMappingEpisodeSurvivesAnUnknownPolicy(t *testing.T) {
	h := newPolicyHarness(t, selectorPolicy(oneGi))
	h.sync(t)
	taggedAsApplied(t, h.a)
	path := filepath.Join(h.a.nfsBasePath, "pv1")
	projects, err := os.ReadFile(h.a.projectsFile)
	if err != nil {
		t.Fatal(err)
	}
	writeEmptyProjectMappings(t, h.a)
	h.sync(t) // the first miss
	claim := h.pv(t, "pv1").Spec.ClaimRef.Name
	setClaim := func(name string, fail bool) {
		pv := h.pv(t, "pv1")
		pv.Spec.ClaimRef.Name = name
		if _, err := h.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		h.failPVCs = fail
	}
	setClaim("unread", true)
	h.sync(t)
	if got := h.a.mappingMissing[path].pv; got != "pv1" {
		t.Fatalf("missing = %v, want the episode kept", h.a.mappingMissing)
	}
	setClaim(claim, false)
	h.sync(t)
	if got, err := os.ReadFile(h.a.projectsFile); err != nil || string(got) != string(projects) {
		t.Fatalf("projects = %q, %v, want %q", got, err, projects)
	}
}

// An older mapping file gives the path to a deleted PV. The check changes
// nothing of what main does when an apply is due.
func staleMapping(t *testing.T, a *QuotaAgent, path string) {
	t.Helper()
	id := strconv.FormatUint(uint64(a.hashProjectName("pv_old")), 10)
	writeFiles(t, map[string]string{a.projectsFile: id + ":" + path + "\n", a.projidFile: "pv_old:" + id + "\n"})
}

func TestLostMappingStaleMappingAndPolicyRaise(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	staleMapping(t, h.a, filepath.Join(h.a.nfsBasePath, "pv1"))
	h.sync(t)
	h.sync(t)
	h.want(t, oneGi, QuotaStatusApplied, "")
	policies := h.dyn.Resource(quotapolicy.GroupVersionResource).Namespace("default")
	p, err := policies.Get(context.Background(), "cap", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p.Object["spec"].(map[string]any)["maxQuota"] = "1536Mi"
	if _, err := policies.Update(context.Background(), p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.sync(t)
	h.want(t, oneGi+oneGi/2, QuotaStatusApplied, "")
}

func TestLostMappingStaleMappingAndPendingReapply(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	staleMapping(t, f.a, f.paths[0])
	f.sync(t)
	f.a.requireReapply(f.paths[0])
	f.sync(t)
	f.wantStatus(t, QuotaStatusApplied, "")
	if got := f.limitsKiB(1); got != "976k" {
		t.Fatalf("limits = %q, want the reapply", got)
	}
	if got := f.read(t, f.a.projectsFile); got != f.projects {
		t.Fatalf("projects = %q, want %q", got, f.projects)
	}
}

func TestLostMappingConflictWithEnforcementOff(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	staleMapping(t, f.a, f.paths[0])
	f.sync(t)
	inner, off := f.runner.fn, true
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if off && name == "xfs_quota" && len(args) > 1 && args[1] == "-f" {
			return []byte(xfsStateOutput("OFF")), nil
		}
		return inner(name, args...)
	}
	for range 3 {
		f.sync(t)
		f.wantStatus(t, QuotaStatusFailed, "LimitsNotEnforced")
		if err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0); !errors.Is(err, quota.ErrNotEnforced) {
			t.Fatalf("ensureQuota = %v", err)
		}
		f.wantStatus(t, QuotaStatusFailed, "LimitsNotEnforced")
	}
	off = false
	f.sync(t)
	f.wantStatus(t, QuotaStatusApplied, "")
}

// Another project's line beside the right ones takes nothing from the volume.
func TestLostMappingSecondLineBesideTheRightOne(t *testing.T) {
	for name, before := range map[string]bool{"before": true, "after": false} {
		t.Run(name, func(t *testing.T) {
			f := newMappedFixture(t, quota.FSTypeXFS, 1)
			theirs := "4343:" + f.paths[0] + "\n"
			projects := f.projects + theirs
			if before {
				projects = theirs + f.projects
			}
			f.write(t, f.a.projectsFile, projects)
			f.write(t, f.a.projidFile, f.projid+"other_4343:4343\n")
			for range 4 {
				f.sync(t)
			}
			f.want(t, 1, 0)
			f.wantStatus(t, QuotaStatusApplied, "")
		})
	}
}

func TestLostMappingOnStandby(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	marker := filepath.Join(t.TempDir(), "active")
	f.a.SetHAActiveFile(marker)
	activate := func() { f.write(t, marker, "") }
	standby := func() {
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
	}
	f.write(t, f.a.projectsFile, "")
	f.sync(t) // a standby sync does not count
	activate()
	f.sync(t)
	f.wantFiles(t, "", f.projid)
	f.sync(t)
	f.wantWrittenBack(t)

	// Becoming standby forgets the sync before.
	f.write(t, f.a.projectsFile, "")
	f.sync(t)
	standby()
	f.sync(t)
	activate()
	f.sync(t)
	f.wantFiles(t, "", f.projid)

	// Taken over by another node in the middle of a pass.
	c := f.a.beginMappingCheck()
	standby()
	f.a.checkMapping(c, f.pv(t, "pv-0"), f.paths[0], &passUsageSnapshot{}, false)
	f.wantFiles(t, "", f.projid)
}

// With nothing lost a sync reads the two files the same number of times however
// many volumes there are; with everything lost each volume gets its two lines.
func TestLostMappingCheckCost(t *testing.T) {
	cost := func(n int) (f *mappedFixture, reads uint64, commands int) {
		f = newMappedFixture(t, quota.FSTypeXFS, n)
		f.sync(t)
		hits, misses, _ := quota.GetMappingCacheStatsForTesting()
		calls := len(f.runner.callsSnapshot())
		f.sync(t)
		hits2, misses2, _ := quota.GetMappingCacheStatsForTesting()
		f.want(t, n, 0)
		return f, hits2 + misses2 - hits - misses, len(f.runner.callsSnapshot()) - calls
	}
	_, reads1, commands1 := cost(1)
	f, reads200, commands200 := cost(200)
	if reads1 != reads200 || commands1 != commands200 {
		t.Fatalf("1 volume: %d reads, %d commands; 200 volumes: %d reads, %d commands",
			reads1, commands1, reads200, commands200)
	}
	mutations := f.mutations()
	losses["both"](t, f)
	f.sync(t)
	f.sync(t)
	f.sync(t)
	f.wantWrittenBack(t)
	if got := f.mutations(); got != mutations {
		t.Fatalf("mutating commands = %d, want %d", got, mutations)
	}
	if got := strings.Count(f.logs.String(), writtenBackLog); got != 200 {
		t.Fatalf("written back %d times, want 200", got)
	}
}

// Under an unknown policy nothing is touched.
func TestLostMappingUnknownPolicyWaits(t *testing.T) {
	h := newPolicyHarness(t, selectorPolicy(oneGi))
	h.sync(t)
	taggedAsApplied(t, h.a)
	writeEmptyProjectMappings(t, h.a)
	// The claim is one whose labels were never read.
	pv := h.pv(t, "pv1")
	pv.Spec.ClaimRef.Name = "unread"
	if _, err := h.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.failPVCs = true
	for range 3 {
		h.sync(t)
	}
	if data, err := os.ReadFile(h.a.projectsFile); err != nil || len(data) != 0 {
		t.Fatalf("projects = %q, %v", data, err)
	}
}

// The drift report was read for another volume before the lines came back.
func TestLostMappingDriftReportReadBefore(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	if err := os.MkdirAll(filepath.Join(h.a.nfsBasePath, "pv2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.CoreV1().PersistentVolumes().Create(context.Background(), newBoundPV("pv2", "/exports/pv2", 2), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.sync(t)
	taggedAsApplied(t, h.a)
	data, err := os.ReadFile(h.a.projectsFile)
	if err != nil {
		t.Fatal(err)
	}
	first, _, _ := strings.Cut(string(data), "\n") // pv1's: applied first
	if err := os.WriteFile(h.a.projectsFile, []byte(first+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.sync(t)
	h.sync(t)
	p, err := h.dyn.Resource(quotapolicy.GroupVersionResource).Namespace("default").Get(context.Background(), "cap", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertConditionStatus(t, p, "Drifted", "False")
}

// Under a policy the lines of the clamped limit come back without an apply, and
// the claim drifts only until then.
func TestLostMappingUnderQuotaPolicy(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	taggedAsApplied(t, h.a)
	before, err := os.ReadFile(h.a.projectsFile)
	if err != nil {
		t.Fatal(err)
	}
	calls := len(h.runner.callsSnapshot())
	writeEmptyProjectMappings(t, h.a)
	for _, want := range []string{"True", "False", "False"} {
		h.sync(t)
		p, err := h.dyn.Resource(quotapolicy.GroupVersionResource).Namespace("default").Get(context.Background(), "cap", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		assertConditionStatus(t, p, "Drifted", want)
	}
	if data, err := os.ReadFile(h.a.projectsFile); err != nil || string(data) != string(before) {
		t.Fatalf("projects = %q, %v; want %q", data, err, before)
	}
	for _, c := range h.runner.callsSnapshot()[calls:] {
		if len(c.args) > 2 && strings.HasPrefix(c.args[2], "limit ") {
			t.Fatalf("applied: %v", c.args)
		}
	}
}

// Each kind of trouble is warned about once.
func TestLostMappingOtherKindOfTroubleIsWarned(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	tag := f.tags[f.paths[0]]
	f.write(t, f.a.projectsFile, "4343:"+f.paths[0]+"\n")
	f.tags[f.paths[0]] = 0
	for range 3 {
		f.sync(t)
	}
	f.want(t, 1, 1)
	f.tags[f.paths[0]] = tag // now the conflict is what stops the line
	f.sync(t)
	f.sync(t)
	f.want(t, 1, 2)
}

// Another PV on the path does not replace the owner's episode with the last one.
func TestLostMappingUnknownPolicyKeepsOnlyItsOwnEpisode(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	f.a.mappingMissing = map[string]missingLine{f.paths[0]: {pv: "pv-0"}}
	other := f.pv(t, "pv-0")
	other.Name = "other"
	now := missingLine{pv: "pv-0", reported: "conflict"}
	c := &mappingCheck{missing: map[string]missingLine{f.paths[0]: now}}
	f.a.checkMapping(c, other, f.paths[0], &passUsageSnapshot{}, true)
	if got := c.missing[f.paths[0]]; got != now {
		t.Fatalf("missing = %+v, want %+v", got, now)
	}
}
