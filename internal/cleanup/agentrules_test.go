package cleanup

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/agent"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// These tests hold the copies in agentrules.go (D1) to what the agent does.

type agentStub struct{}

func (agentStub) Run(name string, _ ...string) ([]byte, error) {
	switch name {
	case "findmnt":
		return []byte("ext4\n"), nil
	case "xfs_quota":
		return []byte("Project quota state on /x (/dev/fake)\n  Enforcement: ON\n"), nil
	}
	return nil, nil
}

// syncAgent runs the real agent over one full sync.
func syncAgent(t *testing.T, base, projects, projid string, pv v1.PersistentVolume) {
	t.Helper()
	pv.Status.Phase = v1.VolumeBound
	pv.Spec.Capacity = v1.ResourceList{v1.ResourceStorage: resource.MustParse("1Gi")}
	ag := agent.NewQuotaAgent(fake.NewSimpleClientset([]runtime.Object{&pv}...), base, "/exports", DefaultProvisionerName)
	ag.SetProcessAllNFS(true)
	ag.SetProjectsFile(projects)
	ag.SetProjidFile(projid)
	ag.SetStateDir("")
	ag.SetSyncInterval(time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("agent: %v", err)
		}
	}()
	for deadline := time.Now().Add(10 * time.Second); ag.LastSuccessfulFullSync().IsZero(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("agent did not finish a sync")
		}
	}
}

func TestAgentDefaultsMatch(t *testing.T) {
	ag := agent.NewQuotaAgent(fake.NewSimpleClientset(), "/export", "/data", "p")
	if ag.ProjectsFile() != DefaultProjectsFile || ag.ProjidFile() != DefaultProjidFile {
		t.Fatalf("agent writes %s, %s", ag.ProjectsFile(), ag.ProjidFile())
	}
	if projectNameAnnotation != agent.AnnotationProjectName {
		t.Fatalf("annotation %q, agent reads %q", projectNameAnnotation, agent.AnnotationProjectName)
	}
}

func TestAgentNamingMatches(t *testing.T) {
	t.Cleanup(quota.SetCommandRunnerForTesting(agentStub{}))
	annotated := nfsPV("pv-annotated", "/exports/dir")
	annotated.Annotations = map[string]string{projectNameAnnotation: "custom"}
	for _, pv := range []v1.PersistentVolume{
		nfsPV("pvc-0a1b2c3d-4e5f-6789-abcd-ef0123456789", "/exports/dir"),
		nfsPV("short", "/exports/dir"), annotated,
	} {
		base, etc := t.TempDir(), t.TempDir()
		if err := os.Mkdir(filepath.Join(base, "dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		projid := filepath.Join(etc, "projid")
		syncAgent(t, base, filepath.Join(etc, "projects"), projid, pv)
		want := projectName(&pv) + ":" + agentID(projectName(&pv)) + "\n"
		if got := readFile(t, projid); got != want {
			t.Errorf("agent wrote %q, this package derives %q", got, want)
		}
	}
}

// The agent retires a stale mapping in a PV's way only if it takes it for its
// own; cleanup must reach the same answer.
func TestAgentRecognitionMatches(t *testing.T) {
	t.Cleanup(quota.SetCommandRunnerForTesting(agentStub{}))
	id := func(offset int) string {
		return strconv.FormatUint(uint64(hashProjectName("pv_old")+uint32(offset)), 10)
	}
	tests := []struct {
		label string
		lines func(path string) (projects, projid string)
		own   bool
	}{
		{"derived", func(p string) (string, string) { return id(0) + ":" + p, "pv_old:" + id(0) }, true},
		{"last probe", func(p string) (string, string) { return id(4095) + ":" + p, "pv_old:" + id(4095) }, true},
		{"past the window", func(p string) (string, string) { return id(4096) + ":" + p, "pv_old:" + id(4096) }, false},
		{"below the hash", func(p string) (string, string) { return id(-1) + ":" + p, "pv_old:" + id(-1) }, false},
		{"no prefix", func(p string) (string, string) { return id(0) + ":" + p, "old:" + id(0) }, false},
		{"two paths", func(p string) (string, string) {
			return id(0) + ":" + p + "\n" + id(0) + ":" + p + "2", "pv_old:" + id(0)
		}, false},
		{"two names", func(p string) (string, string) { return id(0) + ":" + p, "pv_old:" + id(0) + "\nweb:" + id(0) }, false},
		{"no name", func(p string) (string, string) { return id(0) + ":" + p, "" }, false},
	}
	for _, tc := range tests {
		t.Run(tc.label, func(t *testing.T) {
			base, etc := t.TempDir(), t.TempDir()
			path := filepath.Join(base, "dir")
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}
			projects, projid := tc.lines(path)
			opts := Options{ProjectsFile: filepath.Join(etc, "projects"), ProjidFile: filepath.Join(etc, "projid")}
			writeFile(t, opts.ProjectsFile, projects+"\n")
			writeFile(t, opts.ProjidFile, projid+"\n")

			projectsByID, names, err := readMappings(opts)
			if err != nil {
				t.Fatal(err)
			}
			stale := id(0)
			for k := range projectsByID {
				stale = k
			}
			sets := &activeSets{names: map[string]bool{}, live: findLivePaths(nil, "/exports", base, "")}
			_, err = agentClaim(sets, base, stale, names[stale], projectsByID[stale], opts)
			if (err == nil) != tc.own {
				t.Errorf("cleanup recognises = %v (%v), want %v", err == nil, err, tc.own)
			}

			syncAgent(t, base, opts.ProjectsFile, opts.ProjidFile, nfsPV("new", "/exports/dir"))
			retired := !strings.Contains(readFile(t, opts.ProjectsFile), stale+":"+path+"\n")
			if retired != tc.own {
				t.Errorf("agent retired = %v, want %v", retired, tc.own)
			}
		})
	}
}

// A directory the agent would not report as an orphan is never cleaned here.
func TestAgentLivePathsMatch(t *testing.T) {
	base := t.TempDir()
	dirs := []string{"a", "a/b", "c", "c/d", "e", "e/f"}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for label, pv := range map[string]v1.PersistentVolume{
		"matched":   nfsPV("p", "/exports/a/b"),
		"unmatched": nfsPV("p", "/wrong/c"),
		"dotdot":    nfsPV("p", "/exports/a/../c"),
		"export":    nfsPV("p", "/exports"),
	} {
		ag := agent.NewQuotaAgent(fake.NewSimpleClientset([]runtime.Object{&pv}...), base, "/exports", DefaultProvisionerName)
		var orphans []string
		for _, o := range ag.GetOrphans(context.Background()) {
			orphans = append(orphans, o.Path)
		}
		live := findLivePaths([]v1.PersistentVolume{pv}, "/exports", base, DefaultProvisionerName)
		for _, d := range dirs {
			path := filepath.Join(base, d)
			// The agent reports a parent without subdirectories only.
			reportable := strings.Contains(d, "/")
			if reportable && slices.Contains(orphans, path) == live.protects(path) {
				t.Errorf("%s: %s: agent orphan = %v, protected here = %v", label, d, slices.Contains(orphans, path), live.protects(path))
			}
		}
	}
}
