package doctor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// stubRunner answers the read-only commands and records every argv.
type stubRunner struct {
	fsType, state string
	fail          map[string]string // joined argv prefix -> output of a failure
	calls         []string
}

func (s *stubRunner) Run(name string, args ...string) ([]byte, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	s.calls = append(s.calls, line)
	for prefix, out := range s.fail {
		if strings.HasPrefix(line, prefix) {
			return []byte(out), errors.New("exit status 1")
		}
	}
	switch {
	case name == "findmnt":
		return []byte(s.fsType + "\n"), nil
	case name == "df":
		return []byte("Filesystem Type\n/dev/x " + s.fsType + "\n"), nil
	case strings.Contains(line, "state -p"):
		return []byte(s.state), nil
	}
	return nil, nil
}

const stateOn = "Project quota state on /x (/dev/sdb1)\n  Accounting: ON\n  Enforcement: ON\n"

type fixture struct {
	t                 *testing.T
	root, base        string
	runner            *stubRunner
	opts              Options
	env               Env
	objects           []runtime.Object
	client            *fake.Clientset
	missing           map[string]bool   // tools not on PATH
	inodes, linkCount map[string]uint64 // by file name
}

func newFixture(t *testing.T, fsType string) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{t: t, root: root, base: filepath.Join(root, "export"),
		runner:  &stubRunner{fsType: fsType, state: stateOn},
		missing: map[string]bool{}, inodes: map[string]uint64{}, linkCount: map[string]uint64{}}
	f.mkdir("export")
	f.write("proc/self/mountinfo", "20 1 8:1 / / rw - overlay overlay rw\n"+
		"30 20 8:17 /data "+f.base+" rw,relatime shared:1 - "+fsType+" /dev/sdb1 rw,prjquota\n")
	f.write("proc/sys/kernel/osrelease", "6.8.0-test\n")
	f.write("etc/projects", "")
	f.write("etc/projid", "")
	f.opts = Options{NFSBasePath: f.base, NFSServerPath: "/data",
		ProjectsFile: filepath.Join(root, "etc/projects"), ProjidFile: filepath.Join(root, "etc/projid"),
		ProvisionerName: "nfs.csi.k8s.io"}
	t.Cleanup(quota.SetCommandRunnerForTesting(f.runner))
	return f
}

func (f *fixture) mkdir(name string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.root, name), 0o750); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) write(name, content string) {
	f.t.Helper()
	f.mkdir(filepath.Dir(name))
	if err := os.WriteFile(filepath.Join(f.root, name), []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) run() Report {
	if f.client == nil {
		f.client = fake.NewClientset(f.objects...)
	}
	env := Env{
		Root: f.root,
		LookPath: func(tool string) (string, error) {
			if f.missing[tool] {
				return "", errors.New("not found")
			}
			return "/usr/sbin/" + tool, nil
		},
		FileID: func(fi os.FileInfo) (uint64, uint64, bool) {
			links, ok := f.linkCount[fi.Name()]
			if !ok {
				links = 1
			}
			return f.inodes[fi.Name()], links, true
		},
		Client:   func() (kubernetes.Interface, error) { return f.client, nil },
		Hostname: func() (string, error) { return "Node-A", nil },
		Now:      func() time.Time { return time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC) },
	}
	if f.env.Client != nil {
		env.Client = f.env.Client
	}
	return Run(context.Background(), f.opts, env)
}

func check(t *testing.T, r Report, id string) Check {
	t.Helper()
	for _, c := range r.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no check %s", id)
	return Check{}
}

func want(t *testing.T, r Report, id string, status Status, finding ...string) Check {
	t.Helper()
	c := check(t, r, id)
	if c.Status != status {
		t.Errorf("%s: status %s (%s), want %s", id, c.Status, c.Finding, status)
	}
	for _, s := range finding {
		if !strings.Contains(c.Finding, s) {
			t.Errorf("%s: finding %q lacks %q", id, c.Finding, s)
		}
	}
	if (c.Status == Fail || c.Status == Warn) && c.Fix == nil {
		t.Errorf("%s: %s without a fix", id, c.Status)
	}
	return c
}

func pv(name, path string) *v1.PersistentVolume {
	return &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name,
			Annotations: map[string]string{"pv.kubernetes.io/provisioned-by": "nfs.csi.k8s.io"}},
		Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{
			NFS: &v1.NFSVolumeSource{Path: path}}},
		Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
	}
}

func TestChecksAreOrdered(t *testing.T) {
	r := newFixture(t, "xfs").run()
	var ids []string
	for _, c := range r.Checks {
		ids = append(ids, c.ID)
	}
	got := strings.Join(ids, " ")
	if got != "flags base-path filesystem tools enforcement kernel-modules btrfs-subvolumes export-options server-path mapping-files node-label" {
		t.Error(got)
	}
	if r.Failed() {
		t.Error("a healthy host failed", r.Checks)
	}
}
