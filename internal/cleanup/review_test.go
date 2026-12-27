package cleanup

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// leftoverHost is a host whose only candidate is the name line of pv_left.
func leftoverHost(t *testing.T, pvs ...v1.PersistentVolume) (hostLayout, string, *quotaStub) {
	t.Helper()
	h := newHostLayout(t, append([]v1.PersistentVolume{nfsPV("here", "/exports/here")}, pvs...)...)
	if err := os.Mkdir(filepath.Join(h.base, "here"), 0o755); err != nil {
		t.Fatal(err)
	}
	line := "pv_left:" + agentID("pv_left") + "\n"
	writeFile(t, h.opts.ProjectsFile, "")
	writeFile(t, h.opts.ProjidFile, line)
	q := &quotaStub{fsType: "ext4"}
	stubQuota(t, q)
	h.opts.DryRun = false
	return h, line, q
}

// wantLineKept checks that the run lifted nothing and left projid alone.
func wantLineKept(t *testing.T, h hostLayout, q *quotaStub, want, out string) {
	t.Helper()
	if len(q.liftedID) != 0 {
		t.Errorf("lifted %v, want nothing\n%s", q.liftedID, out)
	}
	if got := readFile(t, h.opts.ProjidFile); got != want {
		t.Errorf("projid = %q, want %q\n%s", got, want, out)
	}
}

func TestCleanupStopsOnAMissingMappingFile(t *testing.T) {
	for _, which := range []string{"projects", "projid"} {
		for _, dryRun := range []bool{true, false} {
			t.Run(which+map[bool]string{true: " dry", false: " live"}[dryRun], func(t *testing.T) {
				h, line, q := leftoverHost(t)
				h.opts.DryRun = dryRun
				missing := filepath.Join(t.TempDir(), "typo")
				if which == "projects" {
					h.opts.ProjectsFile = missing
				} else {
					h.opts.ProjidFile = missing
				}
				_, out, err := run(t, h.opts)
				if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), missing) || !strings.Contains(err.Error(), "--"+which+"-file") {
					t.Fatalf("err = %v, want a missing-file error naming %s\n%s", err, missing, out)
				}
				if which == "projects" {
					wantLineKept(t, h, q, line, out)
				}
			})
		}
	}
}

func TestCleanupKeepsLeftoversWhenAPVCannotBeLocated(t *testing.T) {
	h, line, q := leftoverHost(t, csiNoSharePV("nfs.csi.k8s.io"))
	res, out, err := run(t, h.opts)
	if err != nil || res.OrphanedCount != 0 || !strings.Contains(skipReason(res, agentID("pv_left")), "no share") {
		t.Fatalf("err = %v, result %+v\n%s", err, res, out)
	}
	wantLineKept(t, h, q, line, out)
}

func TestCleanupKeepsALeftoverUnlessNoLimitIsConfirmed(t *testing.T) {
	id := agentID("pv_left")
	for label, tc := range map[string]struct {
		report  string
		noState bool
		reason  string // "" removes the line
	}{
		"name column is not read": {"pv_left -- 4 0 102400 1 0 0\n", false, ""},
		"limit by id":             {"#" + id + " -- 4 0 102400 1 0 0\n", false, "100.0 MiB"},
		"state cannot be read":    {"", true, "not enforced"},
		"no row":                  {"", false, ""},
		"row without a limit":     {"#" + id + " -- 4 0 0 1 0 0\n", false, ""},
		"another project's limit": {"#" + id + "0 -- 4 0 102400 1 0 0\n", false, ""},
	} {
		t.Run(label, func(t *testing.T) {
			h, line, q := leftoverHost(t)
			q.report, q.noState = tc.report, tc.noState
			res, out, err := run(t, h.opts)
			if err != nil || res.FailedCount != 0 {
				t.Fatalf("err = %v, result %+v\n%s", err, res, out)
			}
			if tc.reason == "" {
				if res.CleanedCount != 1 {
					t.Fatalf("result %+v\n%s", res, out)
				}
				wantLineKept(t, h, q, "", out)
				return
			}
			if res.CleanedCount != 0 || !strings.Contains(skipReason(res, id), tc.reason) {
				t.Fatalf("result %+v, want skipped for %q\n%s", res, tc.reason, out)
			}
			wantLineKept(t, h, q, line, out)
		})
	}
}

func TestCleanupKeepsALeftoverWhenTheReportFails(t *testing.T) {
	h, line, q := leftoverHost(t)
	t.Cleanup(quota.SetCommandRunnerForTesting(failing{q, "repquota"}))
	res, out, err := run(t, h.opts)
	if err != nil || res.CleanedCount != 0 || !strings.Contains(skipReason(res, agentID("pv_left")), "exit status 1") {
		t.Fatalf("err = %v, result %+v\n%s", err, res, out)
	}
	wantLineKept(t, h, q, line, out)
}

func TestCleanupIgnoresLinesTheRemoverCannotDelete(t *testing.T) {
	id := agentID("pv_old")
	for label, projid := range map[string]string{
		"indented name line":  "  pv_old:" + id + "\n",
		"leading zero":        "pv_old:0" + id + "\n",
		"plus sign":           "pv_old:+" + id + "\n",
		"space before id":     "pv_old: " + id + "\n",
		"space after id":      "pv_old:" + id + " \n",
		"duplicate name line": "pv_old:" + id + "\n  pv_old:5\n",
	} {
		t.Run(label, func(t *testing.T) {
			h, _, q := leftoverHost(t)
			writeFile(t, h.opts.ProjidFile, projid)
			res, out, err := run(t, h.opts)
			if err != nil || res.OrphanedCount != 0 {
				t.Fatalf("err = %v, result %+v\n%s", err, res, out)
			}
			wantLineKept(t, h, q, projid, out)
		})
	}
}

// Another spelling of a number is still a claim on that project.
func TestCleanupNeverLiftsAnIDSpelledTwoWays(t *testing.T) {
	id := agentID("pv_old")
	for label, tc := range map[string]func(dir, live string) (projects, projid string){
		"leftover spelled with a zero": func(_, live string) (string, string) {
			return id + ":" + live + "\n", "pv_old:0" + id + "\n"
		},
		"second path under a zero": func(dir, live string) (string, string) {
			return id + ":" + dir + "\n0" + id + ":" + live + "\n", "pv_old:" + id + "\n"
		},
		"zero in both files": func(dir, _ string) (string, string) {
			return "0" + id + ":" + dir + "\n", "pv_old:0" + id + "\n"
		},
		"indented projects line": func(dir, _ string) (string, string) {
			return "  " + id + ":" + dir + "\n", "pv_old:" + id + "\n"
		},
	} {
		t.Run(label, func(t *testing.T) {
			h, _, q := leftoverHost(t)
			projects, projid := tc(filepath.Join(h.base, "old"), filepath.Join(h.base, "here"))
			writeFile(t, h.opts.ProjectsFile, projects)
			writeFile(t, h.opts.ProjidFile, projid)
			res, out, err := run(t, h.opts)
			if err != nil || res.CleanedCount != 0 {
				t.Fatalf("err = %v, result %+v\n%s", err, res, out)
			}
			wantLineKept(t, h, q, projid, out)
			if got := readFile(t, h.opts.ProjectsFile); got != projects {
				t.Errorf("projects = %q, want %q", got, projects)
			}
		})
	}
}

func appliedPV(name, path string) v1.PersistentVolume {
	pv := nfsPV(name, path)
	pv.Annotations = map[string]string{"nfs.io/quota-status": "applied"}
	return pv
}

// The agent exports base/data; the command is given base.
func TestCleanupRefusesWhenTheFlagsContradictTheMappingFiles(t *testing.T) {
	h := newHostLayout(t, appliedPV("a", "/exports/a"))
	a := h.agentEntry("pv_a", "data/a")
	stale := h.agentEntry("pv_old", "data/live")
	h.write(t, a, stale)
	q := &quotaStub{fsType: "ext4"}
	stubQuota(t, q)
	h.opts.DryRun, h.opts.AllowEmptyPVList = false, true
	before := readFile(t, h.opts.ProjidFile)

	res, out, err := run(t, h.opts)
	if err == nil || res.CleanedCount != 0 {
		t.Fatalf("err = %v, result %+v\n%s", err, res, out)
	}
	for _, want := range []string{a.path, filepath.Join(h.base, "a")} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
	wantLineKept(t, h, q, before, out)

	h.opts.DryRun = true
	if _, out, err = run(t, h.opts); err != nil || !strings.Contains(out, "would be refused") {
		t.Fatalf("dry run: err = %v\n%s", err, out)
	}
}

func TestCleanupAcceptsLegitimatePathDifferences(t *testing.T) {
	elsewhere := nfsPV("a", "/exports/new") // recreated, not applied yet
	for label, tc := range map[string]struct {
		pvs []v1.PersistentVolume
		dir string
	}{
		"basename fallback":             {[]v1.PersistentVolume{appliedPV("a", "/wrong/x/a")}, "a"},
		"recreated volume not applied":  {[]v1.PersistentVolume{elsewhere}, "a"},
		"one of two names matches":      {[]v1.PersistentVolume{appliedPV("a", "/exports/a"), appliedPV("a", "/exports/b")}, "a"},
		"server path with trailing dot": {[]v1.PersistentVolume{appliedPV("a", "/exports/./a/")}, "a"},
	} {
		t.Run(label, func(t *testing.T) {
			h := newHostLayout(t, tc.pvs...)
			gone := h.agentEntry("pv_gone", "gone")
			h.write(t, h.agentEntry("pv_a", tc.dir), gone)
			q := &quotaStub{fsType: "ext4"}
			stubQuota(t, q)
			h.opts.DryRun = false
			res, out, err := run(t, h.opts)
			if err != nil || res.CleanedCount != 1 {
				t.Fatalf("err = %v, result %+v\n%s", err, res, out)
			}
		})
	}
}

// The recheck before each removal applies the same blocks.
func TestCleanupRechecksALeftover(t *testing.T) {
	here := nfsPV("here", "/exports/here")
	for label, tc := range map[string]struct {
		change func(h hostLayout)
		second []v1.PersistentVolume
		reason string
	}{
		"name now derived by a PV": {func(hostLayout) {}, []v1.PersistentVolume{here, nfsPV("left", "/exports/left")}, "changed since"},
		"projects line appeared": {func(h hostLayout) {
			writeFile(t, h.opts.ProjectsFile, agentID("pv_left")+":"+h.base+"/left\n")
		}, []v1.PersistentVolume{here}, "changed since"},
		"a PV cannot be located": {func(hostLayout) {}, []v1.PersistentVolume{here, csiNoSharePV("nfs.csi.k8s.io")}, "no share"},
	} {
		t.Run(label, func(t *testing.T) {
			h, line, q := leftoverHost(t)
			srv := apiServer(t, func(n int, _ *http.Request) *v1.PersistentVolumeList {
				if n == 1 {
					return &v1.PersistentVolumeList{Items: []v1.PersistentVolume{here}}
				}
				tc.change(h)
				return &v1.PersistentVolumeList{Items: tc.second}
			})
			h.opts.Kubeconfig = writeKubeconfig(t, srv.URL)
			res, out, err := run(t, h.opts)
			if err != nil || res.CleanedCount != 0 || !strings.Contains(skipReason(res, agentID("pv_left")), tc.reason) {
				t.Fatalf("err = %v, result %+v\n%s", err, res, out)
			}
			wantLineKept(t, h, q, line, out)
		})
	}
}

func TestCleanupRefusalStopsTheRunBeforeAnyRemoval(t *testing.T) {
	h, gone, q := goneOnDisk(t)
	res, out, err := run(t, h.opts)
	if err == nil || !strings.HasPrefix(err.Error(), "refusing to remove") || res.FailedCount != 0 || len(q.liftedID) != 0 {
		t.Fatalf("err = %v, result %+v\n%s", err, res, out)
	}
	if strings.Contains(out, "Cleaning up") {
		t.Errorf("a refused run started removing:\n%s", out)
	}
	wantKept(t, h, gone)
}

// What ties a cluster to this export, and what does not.
func TestCleanupRefusalTies(t *testing.T) {
	for label, tc := range map[string]struct {
		pv       v1.PersistentVolume
		dir      string // created under base
		projects string // extra projects line path, relative to base ("." is base)
		projid   string // extra projid name
		leftover bool   // add a name line, a candidate no PV path protects
		tied     bool
	}{
		"fallback path is no tie":   {pv: nfsPV("x", "/other/x"), dir: "x"},
		"the base path is no tie":   {pv: nfsPV("x", "/exports"), projects: ".", leftover: true},
		"project name alone ties":   {pv: nfsPV("x", "/exports/x"), projid: "pv_x", tied: true},
		"projects line alone ties":  {pv: nfsPV("x", "/exports/x"), projects: "x", tied: true},
		"directory alone ties":      {pv: nfsPV("x", "/exports/x"), dir: "x", tied: true},
		"nothing of this cluster's": {pv: nfsPV("x", "/exports/x")},
	} {
		t.Run(label, func(t *testing.T) {
			h := newHostLayout(t, tc.pv)
			gone := h.agentEntry("pv_gone", "gone")
			h.write(t, gone)
			if tc.projects != "" {
				appendFile(t, h.opts.ProjectsFile, "7:"+filepath.Join(h.base, tc.projects)+"\n")
			}
			if tc.projid != "" {
				appendFile(t, h.opts.ProjidFile, tc.projid+":9\n")
			}
			if tc.leftover {
				appendFile(t, h.opts.ProjidFile, "pv_left:"+agentID("pv_left")+"\n")
			}
			if tc.dir != "" {
				if err := os.Mkdir(filepath.Join(h.base, tc.dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			stubQuota(t, &quotaStub{fsType: "ext4"})
			_, out, err := run(t, h.opts)
			if err != nil {
				t.Fatal(err)
			}
			if refused := strings.Contains(out, "none of the 1 listed"); refused == tc.tied {
				t.Errorf("refused = %v, want tied %v\n%s", refused, tc.tied, out)
			}
		})
	}
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	writeFile(t, path, readFile(t, path)+content)
}

type failing struct {
	quota.CommandRunner
	command string
}

func (f failing) Run(name string, args ...string) ([]byte, error) {
	if name == f.command {
		return nil, errors.New("exit status 1")
	}
	return f.CommandRunner.Run(name, args...)
}

func TestVerifyRetiredReportsALineStillThere(t *testing.T) {
	h := newHostLayout(t)
	claim := quota.ProjectClaim{IDs: []string{"9"}, Names: []string{"pv_a"}, Paths: []string{"/x/a"}}
	for label, tc := range map[string]struct {
		projects, projid string
		left             bool
	}{
		"gone":                     {"", "web:7\n", false},
		"projects line":            {"  9:/x/a\n", "", true},
		"projects line with zeros": {"09:/x/a\n", "", true},
		"name line":                {"", "  pv_a:9\n", true},
	} {
		t.Run(label, func(t *testing.T) {
			writeFile(t, h.opts.ProjectsFile, tc.projects)
			writeFile(t, h.opts.ProjidFile, tc.projid)
			if err := verifyRetired(claim, h.opts); (err != nil) != tc.left {
				t.Errorf("err = %v, want a remaining line %v", err, tc.left)
			}
		})
	}
}

const ext4Header = "*** Report for project quotas on device /dev/fake\nProject         used    soft    hard  grace    used  soft  hard  grace\n----------------------------------------------------------------------\n"

// A row or an output that does not say what the limit is keeps a leftover.
func TestCleanupKeepsALeftoverWhenTheReportDoesNotSayItsLimit(t *testing.T) {
	id := agentID("pv_left")
	for label, tc := range map[string]struct{ report, reason string }{
		"hard limit is not a number": {"#" + id + " -- 4 0 none 1 0 0\n", "cannot read the hard limit"},
		"too few columns":            {"#" + id + " -- 4\n", "cannot read the hard limit"},
		"by id, too few columns":     {"#" + id + " -- 4 0\n", "cannot read the hard limit"},
		"denied for a project":       {ext4Header + "repquota: Cannot get quota for project 7 from kernel on /dev/fake: Operation not permitted\n\n\n", "Cannot get quota for"},
		"stopped after the header":   {ext4Header, "stopped after the report header"},
		"stopped after a row":        {ext4Header + "#0        --      20       0       0              2     0     0\n", "stopped before the end of the report"},
	} {
		t.Run(label, func(t *testing.T) {
			h, line, q := leftoverHost(t)
			q.report, q.cutOff = tc.report, strings.HasPrefix(label, "stopped")
			res, out, err := run(t, h.opts)
			if err != nil || res.FailedCount != 0 || res.CleanedCount != 0 || !strings.Contains(skipReason(res, id), tc.reason) {
				t.Fatalf("err = %v, result %+v, want skipped for %q\n%s", err, res, tc.reason, out)
			}
			wantLineKept(t, h, q, line, out)
		})
	}
}

func TestCleanupKeepsLinesWhenTheReadBackStatesAToolError(t *testing.T) {
	const denied = "XFS_GETQUOTA: Operation not permitted\n"
	for label, tc := range map[string]struct{ fsType, report, xfsReport, reason string }{
		"ext4 denied":        {"ext4", ext4Header + "repquota: Cannot get quota for project 7 from kernel on /dev/fake: Operation not permitted\n\n\n", "", "Cannot get quota for"},
		"ext4 header only":   {"ext4", ext4Header, "", "stopped after the report header"},
		"ext4 cut off":       {"ext4", ext4Header + "#0        --      20       0       0              2     0     0\n", "", "stopped before the end of the report"},
		"xfs denied, no row": {"xfs", "", denied, "XFS_GETQUOTA: Operation not permitted"},
	} {
		t.Run(label, func(t *testing.T) {
			h := newHostLayout(t)
			gone := h.agentEntry("pv_gone", "gone")
			h.write(t, gone)
			q := &quotaStub{fsType: tc.fsType, report: tc.report, cutOff: true, xfsReport: tc.xfsReport, stuck: true}
			stubQuota(t, q)
			h.opts.DryRun, h.opts.AllowEmptyPVList = false, true
			projects, projid := readFile(t, h.opts.ProjectsFile), readFile(t, h.opts.ProjidFile)

			res, out, err := run(t, h.opts)
			if err == nil || res.FailedCount != 1 || res.CleanedCount != 0 {
				t.Fatalf("err = %v, result %+v\n%s", err, res, out)
			}
			for _, want := range []string{"limit not confirmed as lifted", tc.reason} {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			if !slices.Equal(q.liftedID, []string{gone.id}) {
				t.Errorf("lifted %v, want %s", q.liftedID, gone.id)
			}
			if readFile(t, h.opts.ProjectsFile) != projects || readFile(t, h.opts.ProjidFile) != projid {
				t.Errorf("lines must stay:\n%s", out)
			}
		})
	}
}

// --path is a parent of the agent's base path, so no PV path protects the data.
func TestCleanupKeepsAPathThatLooksLikeAPVsUnderAnotherBase(t *testing.T) {
	csiSubDir := v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-csi"},
		Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{
			CSI: &v1.CSIPersistentVolumeSource{Driver: "nfs.csi.k8s.io", VolumeAttributes: map[string]string{"share": "/exports", "subDir": "ns/pvc-a"}},
		}},
	}
	for label, tc := range map[string]struct {
		pv   v1.PersistentVolume
		dir  string
		kept bool
	}{
		"parent of the base":       {nfsPV("x", "/exports/pvc-a"), "export/pvc-a", true},
		"unmatched server path":    {nfsPV("x", "/wrong/pvc-a"), "export/pvc-a", true},
		"nested":                   {nfsPV("x", "/exports/ns/pvc-a"), "export/ns/pvc-a", true},
		"CSI share and subDir":     {csiSubDir, "export/ns/pvc-a", true},
		"longer name":              {nfsPV("x", "/exports/pvc-a"), "export/xpvc-a", false},
		"name with a suffix":       {nfsPV("x", "/exports/pvc-a"), "export/pvc-a-old", false},
		"only the last segment":    {nfsPV("x", "/exports/ns/pvc-a"), "export/other/pvc-a", false},
		"longer parent name":       {nfsPV("x", "/exports/ns/pvc-a"), "export/xns/pvc-a", false},
		"stale beside a PV's name": {nfsPV("x", "/exports/pvc-a"), "pvc-old", false},
	} {
		t.Run(label, func(t *testing.T) {
			h := newHostLayout(t, tc.pv)
			stale := h.agentEntry("pv_old", tc.dir)
			h.write(t, stale)
			q := &quotaStub{fsType: "ext4"}
			stubQuota(t, q)
			h.opts.AllowEmptyPVList = true
			const reason = "check --path"

			dry, out, err := run(t, h.opts)
			if err != nil || strings.Contains(skipReason(dry, stale.id), reason) != tc.kept {
				t.Fatalf("dry run: err = %v, result %+v, want kept %v\n%s", err, dry, tc.kept, out)
			}
			if tc.kept && !strings.Contains(out, reason) {
				t.Errorf("plan lacks %q:\n%s", reason, out)
			}

			h.opts.DryRun = false
			before := readFile(t, h.opts.ProjidFile)
			res, out, err := run(t, h.opts)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if !tc.kept {
				if res.CleanedCount != 1 || !slices.Equal(q.liftedID, []string{stale.id}) || readFile(t, h.opts.ProjidFile) != "" {
					t.Fatalf("result %+v, lifted %v\n%s", res, q.liftedID, out)
				}
				return
			}
			wantLineKept(t, h, q, before, out)
			if got := readFile(t, h.opts.ProjectsFile); got != stale.id+":"+stale.path+"\n" {
				t.Errorf("projects = %q\n%s", got, out)
			}
		})
	}
}

func TestCleanupAuditsALeftoverAndALiftedOrphanApart(t *testing.T) {
	h, line, _ := leftoverHost(t)
	gone := h.agentEntry("pv_gone", "gone")
	writeFile(t, h.opts.ProjectsFile, gone.id+":"+gone.path+"\n")
	writeFile(t, h.opts.ProjidFile, line+gone.name+":"+gone.id+"\n")
	h.opts.AuditLogPath = filepath.Join(t.TempDir(), "audit.log")

	res, out, err := run(t, h.opts)
	if err != nil || res.CleanedCount != 2 {
		t.Fatalf("err = %v, result %+v\n%s", err, res, out)
	}
	entries, _, err := audit.QueryLog(h.opts.AuditLogPath, audit.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range entries {
		got[e.ProjectName] = e.Reason
	}
	if len(entries) != 2 || got["pv_left"] != "cleanup_leftover" || got["pv_gone"] != "cleanup_command" {
		t.Errorf("reasons = %v", got)
	}
}

// repquotaRows is repquota's output on a real ext4 host: with -v it ends the
// same way as without, three line feeds after the last row.
func repquotaRows(rows ...string) string {
	return ext4Header + "#0        --      20       0       0              2     0     0\n" + strings.Join(rows, "") + "\n\n"
}

func sawRepquota(t *testing.T, q *quotaStub, argv, out string) {
	t.Helper()
	if !slices.Contains(q.calls, "repquota "+argv) {
		t.Errorf("commands = %q, want repquota %q\n%s", q.calls, argv, out)
	}
}

// A project with a limit and no usage is listed only with -v.
func TestCleanupReadsALeftoversExt4LimitByID(t *testing.T) {
	id := agentID("pv_left")
	unused := "#" + id + "     --       0       0   10240              0     0     0\n"
	used := "--       4       0   10240              1     0     0\n"
	for label, tc := range map[string]struct {
		plain, report string
		kept          bool
	}{
		"limit, no usage":              {repquotaRows(), repquotaRows(unused), true},
		"host projid has another name": {repquotaRows("other_name " + used), repquotaRows("#" + id + " " + used), true},
		"host projid has no such name": {repquotaRows("pv_left " + used), repquotaRows(), false},
		"no row":                       {repquotaRows(), repquotaRows(), false},
	} {
		t.Run(label, func(t *testing.T) {
			h, line, q := leftoverHost(t)
			q.plain, q.report = tc.plain, tc.report
			res, out, err := run(t, h.opts)
			if err != nil || res.FailedCount != 0 {
				t.Fatalf("err = %v, result %+v\n%s", err, res, out)
			}
			sawRepquota(t, q, "-P -n -v "+h.base, out)
			if !tc.kept {
				if res.CleanedCount != 1 {
					t.Fatalf("result %+v\n%s", res, out)
				}
				wantLineKept(t, h, q, "", out)
				return
			}
			if res.CleanedCount != 0 || !strings.Contains(skipReason(res, id), "a limit of 10.0 MiB is still reported") {
				t.Fatalf("result %+v, want the line kept for its limit\n%s", res, out)
			}
			wantLineKept(t, h, q, line, out)
		})
	}
}

func TestCleanupReadsALiftedOrphansExt4LimitByID(t *testing.T) {
	id := agentID("pv_gone")
	for label, tc := range map[string]struct {
		row    string // of the orphan after the lift
		reason string // "" retires it
	}{
		"limit zeroed":            {"#" + id + "     --       4       0       0              1     0     0\n", ""},
		"limit remains, no usage": {"#" + id + "     --       0       0   10240              0     0     0\n", "a limit of 10.0 MiB is still reported"},
		"no row":                  {"", ""},
		"unreadable hard limit":   {"#" + id + "     --       4       0    none              1     0     0\n", "cannot read the hard limit"},
	} {
		t.Run(label, func(t *testing.T) {
			h, gone, q := goneOnDisk(t, nfsPV("here", "/exports/here"))
			if err := os.Mkdir(h.base+"/here", 0o755); err != nil {
				t.Fatal(err)
			}
			q.stuck, q.plain, q.report = true, repquotaRows(), repquotaRows(tc.row)
			res, out, err := run(t, h.opts)
			sawRepquota(t, q, "-P -n -v "+h.base, out)
			if !slices.Equal(q.liftedID, []string{gone.id}) {
				t.Fatalf("lifted %v, want %s\n%s", q.liftedID, gone.id, out)
			}
			if tc.reason == "" {
				if err != nil || res.CleanedCount != 1 || readFile(t, h.opts.ProjidFile) != "" {
					t.Fatalf("err = %v, result %+v\n%s", err, res, out)
				}
				return
			}
			if err == nil || res.CleanedCount != 0 || !strings.Contains(out, tc.reason) {
				t.Fatalf("err = %v, result %+v, want kept for %q\n%s", err, res, tc.reason, out)
			}
			wantKept(t, h, gone)
		})
	}
}

// The one case removed here that the name-keyed read kept: the host maps our
// name to another ID. Its limit is that ID's, which is left alone.
func TestCleanupIgnoresALimitTheHostListsUnderOurNameForAnotherID(t *testing.T) {
	const other = "4711"
	row := "--       4       0   10240              1     0     0\n"
	h, line, q := leftoverHost(t)
	writeFile(t, h.opts.ProjidFile, line+"web:"+other+"\n")
	q.plain, q.report = repquotaRows("pv_left "+row), repquotaRows("#"+other+" "+row)

	res, out, err := run(t, h.opts)
	if err != nil || res.CleanedCount != 1 {
		t.Fatalf("err = %v, result %+v\n%s", err, res, out)
	}
	wantLineKept(t, h, q, "web:"+other+"\n", out)
	for _, call := range q.calls {
		if strings.Contains(call, other) {
			t.Errorf("a command names project %s: %q", other, call)
		}
	}
}
