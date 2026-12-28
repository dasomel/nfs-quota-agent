package cleanup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// quotaStub answers df and repquota and records limit removals.
type quotaStub struct {
	mu     sync.Mutex
	fsType string
	report string // repquota -P -n -v; "#<id>" rows, ended as a completed report is
	cutOff bool   // report is all of the output: the scan stopped there
	// plain answers repquota -P, which names rows and omits unused projects.
	plain    string
	failID   string
	liftedID []string
	calls    []string // every command with its argv
	stuck    bool     // the lift exits 0 but the report keeps the limit
	readErr  error    // returned by repquota once something was lifted
	noState  bool     // xfs_quota prints no project quota state
	// xfsReport answers xfs_quota's report commands.
	xfsReport string
}

func (q *quotaStub) Run(name string, args ...string) ([]byte, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls = append(q.calls, name+" "+strings.Join(args, " "))
	switch name {
	case "df":
		return []byte("Filesystem Type 1K-blocks Used Available Use% Mounted on\n/dev/fake " + q.fsType + " 100 1 99 1% /data\n"), nil
	case "repquota":
		if len(q.liftedID) > 0 && q.readErr != nil {
			return nil, q.readErr
		}
		if len(q.liftedID) > 0 && !q.stuck {
			return []byte("\n\n"), nil
		}
		if len(args) != 4 || !slices.Equal(args[:3], []string{"-P", "-n", "-v"}) {
			return []byte(q.plain), nil
		}
		if q.cutOff {
			return []byte(q.report), nil
		}
		return []byte(q.report + "\n\n"), nil
	case "xfs_quota": // the enforcement state, also asked for on ext4
		cmd := strings.Join(args, " ")
		if id, ok := strings.CutPrefix(cmd, "-x -c limit -p bhard=0 "); ok {
			id, _, _ = strings.Cut(id, " ")
			q.liftedID = append(q.liftedID, id)
			return nil, nil
		}
		if strings.HasPrefix(cmd, "-x -c report ") {
			return []byte(q.xfsReport), nil
		}
		if q.noState {
			return nil, nil
		}
		return []byte("Project quota state on /x (/dev/fake)\n  Enforcement: ON\n"), nil
	case "setquota":
		if args[1] == q.failID {
			return []byte("boom"), errors.New("exit status 1")
		}
		q.liftedID = append(q.liftedID, args[1])
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected command %q %v", name, args)
}

func stubQuota(t *testing.T, q *quotaStub) {
	t.Helper()
	t.Cleanup(quota.SetCommandRunnerForTesting(q))
}

// hostLayout is a base directory plus mapping files outside it, as on a chart
// install where the agent writes /etc/projects and /etc/projid.
type hostLayout struct {
	base string
	opts Options
}

func newHostLayout(t *testing.T, pvs ...v1.PersistentVolume) hostLayout {
	t.Helper()
	srv := fakeAPIServer(t, pvs...)
	t.Cleanup(srv.Close)
	base, etc := t.TempDir(), t.TempDir()
	return hostLayout{base: base, opts: Options{
		BasePath: base, PathGiven: true, NfsServerPath: "/exports", Kubeconfig: writeKubeconfig(t, srv.URL),
		ProjectsFile: filepath.Join(etc, "projects"), ProjidFile: filepath.Join(etc, "projid"),
		DryRun: true, Force: true,
	}}
}

type entry struct{ id, name, path string }

func (h hostLayout) write(t *testing.T, entries ...entry) {
	t.Helper()
	var projects, projid strings.Builder
	for _, e := range entries {
		fmt.Fprintf(&projects, "%s:%s\n", e.id, e.path)
		fmt.Fprintf(&projid, "%s:%s\n", e.name, e.id)
	}
	writeFile(t, h.opts.ProjectsFile, projects.String())
	writeFile(t, h.opts.ProjidFile, projid.String())
}

func (h hostLayout) agentEntry(name, dir string) entry {
	return entry{agentID(name), name, filepath.Join(h.base, dir)}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func run(t *testing.T, opts Options) (*Result, string, error) {
	t.Helper()
	var res *Result
	var err error
	out := captureStdout(t, func() { res, err = RunCleanup(opts) })
	return res, out, err
}

func nfsPV(name, path string) v1.PersistentVolume {
	return v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{
			NFS: &v1.NFSVolumeSource{Path: path},
		}},
	}
}

func orphanIDs(res *Result) []string {
	var ids []string
	for _, o := range res.Orphans {
		ids = append(ids, o.ProjectID)
	}
	slices.Sort(ids)
	return ids
}

func skipReason(res *Result, id string) string {
	for _, s := range res.Skipped {
		if s.ProjectID == id {
			return s.Reason
		}
	}
	return ""
}

func TestCleanupReadsAgentFilesAndRemovesExactlyWhatDryRunListed(t *testing.T) {
	h := newHostLayout(t, nfsPV("pv-live", "/exports/live"))
	gone, live := h.agentEntry("pv_gone", "gone"), h.agentEntry("pv_pv_live", "live")
	admin := entry{"7", "webroot", filepath.Join(h.base, "admin")}
	adminPrefixed := entry{"8", "pv_backups", filepath.Join(h.base, "backups")}
	outside := entry{agentID("pv_out"), "pv_out", "/srv/elsewhere"}
	baseItself := entry{agentID("pv_base"), "pv_base", h.base}
	dotdot := entry{agentID("pv_dots"), "pv_dots", h.base + "/a/../dots"}
	h.write(t, gone, live, admin, adminPrefixed, outside, baseItself, dotdot)
	if err := os.Mkdir(gone.path, 0o755); err != nil {
		t.Fatal(err)
	}
	q := &quotaStub{fsType: "ext4", plain: "pv_gone -- 4 0 102400 1 0 0\n"}
	stubQuota(t, q)
	before := readFile(t, h.opts.ProjectsFile)

	dry, out, err := run(t, h.opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := orphanIDs(dry); !slices.Equal(got, []string{gone.id}) {
		t.Fatalf("dry run orphans = %v, want only %s\n%s", got, gone.id, out)
	}
	for _, want := range []string{gone.id, gone.name, gone.path, "100.0 MiB", h.opts.ProjectsFile, "--dry-run=false"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run output lacks %q:\n%s", want, out)
		}
	}
	for id, want := range map[string]string{
		admin.id: "not derived", adminPrefixed.id: "not one the agent derives", outside.id: "outside",
		baseItself.id: "base path itself", dotdot.id: `".."`,
	} {
		if got := skipReason(dry, id); !strings.Contains(got, want) {
			t.Errorf("skip reason of %s = %q, want %q", id, got, want)
		}
	}
	if len(q.liftedID) != 0 || readFile(t, h.opts.ProjectsFile) != before {
		t.Fatal("dry run changed something")
	}

	h.opts.DryRun = false
	res, out, err := run(t, h.opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.CleanedCount != 1 || !slices.Equal(q.liftedID, []string{gone.id}) {
		t.Fatalf("cleaned %d, lifted %v, want only %s\n%s", res.CleanedCount, q.liftedID, gone.id, out)
	}
	if want := strings.Replace(before, gone.id+":"+gone.path+"\n", "", 1); readFile(t, h.opts.ProjectsFile) != want {
		t.Errorf("projects = %q, want %q", readFile(t, h.opts.ProjectsFile), want)
	}
	projid := readFile(t, h.opts.ProjidFile)
	if strings.Contains(projid, "pv_gone:") || strings.Count(projid, "\n") != 6 {
		t.Errorf("projid = %q, want only pv_gone removed", projid)
	}
	if _, err := os.Stat(gone.path); err != nil {
		t.Errorf("directory must be kept: %v", err)
	}
}

func TestCleanupNeverRemovesWhatAPVMayUse(t *testing.T) {
	csiNoShare := v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-noshare"},
		Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{
			CSI: &v1.CSIPersistentVolumeSource{Driver: DefaultProvisionerName},
		}},
	}
	named := nfsPV("pv-named", "/exports/other")
	named.Annotations = map[string]string{projectNameAnnotation: "pv_shared"}
	local := v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-local"},
		Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{
			Local: &v1.LocalVolumeSource{Path: "/disk/localdir"},
		}},
	}
	tests := map[string]struct {
		pvs       []v1.PersistentVolume
		name, dir string
	}{
		"unmatched server path (fallback)": {[]v1.PersistentVolume{nfsPV("a", "/wrong/x/dir")}, "pv_old", "dir"},
		"unmatched server path, nested":    {[]v1.PersistentVolume{nfsPV("a", "/wrong/x/dir")}, "pv_old", "x/dir"},
		"two PVs on one path":              {[]v1.PersistentVolume{nfsPV("a", "/exports/dir"), nfsPV("b", "/exports/dir")}, "pv_old", "dir"},
		"PV inside the directory":          {[]v1.PersistentVolume{nfsPV("a", "/exports/dir/sub")}, "pv_old", "dir"},
		"PV above the directory":           {[]v1.PersistentVolume{nfsPV("a", "/exports/dir")}, "pv_old", "dir/sub"},
		"local PV":                         {[]v1.PersistentVolume{local}, "pv_old", "localdir"},
		"PV of the whole export":           {[]v1.PersistentVolume{nfsPV("a", "/exports")}, "pv_old", "dir"},
		"CSI PV without share":             {[]v1.PersistentVolume{csiNoShare}, "pv_old", "dir"},
		"project name still in use":        {[]v1.PersistentVolume{named}, "pv_shared", "dir"},
	}
	for label, tc := range tests {
		t.Run(label, func(t *testing.T) {
			h := newHostLayout(t, tc.pvs...)
			h.write(t, h.agentEntry(tc.name, tc.dir))
			q := &quotaStub{fsType: "ext4"}
			stubQuota(t, q)
			before := readFile(t, h.opts.ProjectsFile)
			h.opts.DryRun = false
			res, out, err := run(t, h.opts)
			if err != nil {
				t.Fatal(err)
			}
			if res.OrphanedCount != 0 || len(q.liftedID) != 0 || readFile(t, h.opts.ProjectsFile) != before {
				t.Fatalf("a PV may use %s, but:\n%s", tc.dir, out)
			}
		})
	}
}

func TestCleanupSkipsInconsistentMappings(t *testing.T) {
	h := newHostLayout(t)
	two, shared := h.agentEntry("pv_two", "one"), h.agentEntry("pv_shared_path", "shared")
	h.write(t, two, entry{two.id, two.name, filepath.Join(h.base, "two")}, shared, entry{"9", "webroot", shared.path})
	stubQuota(t, &quotaStub{fsType: "ext4"})
	res, out, err := run(t, h.opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.OrphanedCount != 0 {
		t.Fatalf("orphans = %v, want none\n%s", orphanIDs(res), out)
	}
}

func TestCleanupFailureKeepsMappingAndAudits(t *testing.T) {
	h := newHostLayout(t)
	bad, good := h.agentEntry("pv_bad", "bad"), h.agentEntry("pv_good", "good")
	h.write(t, bad, good)
	q := &quotaStub{fsType: "ext4", failID: bad.id}
	stubQuota(t, q)
	h.opts.DryRun = false
	h.opts.AllowEmptyPVList = true
	h.opts.AuditLogPath = filepath.Join(t.TempDir(), "audit.log")

	res, out, err := run(t, h.opts)
	if err == nil {
		t.Fatalf("want an error when a limit cannot be lifted\n%s", out)
	}
	if res.FailedCount != 1 || res.CleanedCount != 1 {
		t.Fatalf("result = %+v, want 1 failed, 1 cleaned", res)
	}
	projects, projid := readFile(t, h.opts.ProjectsFile), readFile(t, h.opts.ProjidFile)
	if !strings.Contains(projects, bad.id+":"+bad.path) || !strings.Contains(projid, "pv_bad:") {
		t.Errorf("lines of the failed entry must remain: %q %q", projects, projid)
	}
	if strings.Contains(projects, good.path) {
		t.Errorf("the other entry should be removed: %q", projects)
	}

	entries, _, err := audit.QueryLog(h.opts.AuditLogPath, audit.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range entries {
		id := strconv.FormatUint(uint64(e.ProjectID), 10)
		if e.Action != audit.ActionDelete || e.Reason != audit.ReasonCleanupCommand || e.FSType != "ext4" || (e.Error == "") != e.Success {
			t.Errorf("unexpected entry %+v", e)
		}
		got[id+" "+e.Path] = e.Success
	}
	if len(entries) != 2 || got[bad.id+" "+bad.path] || !got[good.id+" "+good.path] {
		t.Errorf("audit = %v, want bad failed and good succeeded", got)
	}
}

func TestCleanupUnwritableAuditLogRemovesNothing(t *testing.T) {
	h := newHostLayout(t)
	h.write(t, h.agentEntry("pv_gone", "gone"))
	q := &quotaStub{fsType: "ext4"}
	stubQuota(t, q)
	h.opts.DryRun = false
	h.opts.AllowEmptyPVList = true
	h.opts.AuditLogPath = t.TempDir() // a directory
	if _, _, err := run(t, h.opts); err == nil || len(q.liftedID) != 0 {
		t.Fatalf("err = %v, lifted %v; want an error and nothing lifted", err, q.liftedID)
	}
}

func TestCleanupWarnsAboutOldMappingFiles(t *testing.T) {
	h := newHostLayout(t)
	h.write(t)
	stubQuota(t, &quotaStub{fsType: "ext4"})
	old := filepath.Join(h.base, "projects")
	writeFile(t, old, "100:"+filepath.Join(h.base, "legacy")+"\n")

	res, out, err := run(t, h.opts)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("WARNING: %s exists and differs from %s", old, h.opts.ProjectsFile)
	if !strings.Contains(out, want) || res.ScannedCount != 0 {
		t.Fatalf("want %q and the old file unread, scanned %d:\n%s", want, res.ScannedCount, out)
	}

	h.opts.ProjectsFile = old
	if _, out, _ = run(t, h.opts); strings.Contains(out, "WARNING: "+old) {
		t.Fatalf("no warning when the flag names the old file:\n%s", out)
	}
}

func TestCleanupBtrfs(t *testing.T) {
	stubQuota(t, &quotaStub{fsType: "btrfs"})
	res, out, err := run(t, Options{BasePath: t.TempDir(), DryRun: false, Force: true})
	if err != nil || res.CleanedCount != 0 || !strings.Contains(out, "not supported for Btrfs") {
		t.Fatalf("err = %v, result = %+v, output:\n%s", err, res, out)
	}
}
