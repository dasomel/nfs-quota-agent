package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

type settingsFile struct {
	Version         int    `json:"version"`
	NFSBasePath     string `json:"nfsBasePath"`
	NFSServerPath   string `json:"nfsServerPath"`
	ProvisionerName string `json:"provisionerName"`
}

func readSettings(t *testing.T, stateDir string) (settingsFile, bool) {
	t.Helper()
	var s settingsFile
	data, err := os.ReadFile(filepath.Join(stateDir, "agent-settings.json"))
	if os.IsNotExist(err) {
		return s, false
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	return s, true
}

// startAndStop runs the agent for long enough to start.
func startAndStop(a *QuotaAgent) error {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	return a.Run(ctx)
}

// The record is made of the values the agent computes local paths with, and is
// there before the first quota write.
func TestRun_RecordsTheSettingsItUses(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	a := f.a
	a.nfsBasePath += "/"
	a.quotaPath = a.nfsBasePath
	a.nfsServerPath = "/exports/"
	a.provisionerName = "example.com/nfs"
	if err := os.Mkdir(filepath.Join(a.nfsBasePath, "v"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), newBoundPV("v", "/exports/v", 2), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var wrote, recordedFirst bool
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if !wrote && strings.Contains(strings.Join(args, " "), "limit -p") {
			wrote = true
			_, recordedFirst = readSettings(t, a.stateDir)
		}
		return inner(name, args...)
	}

	if err := startAndStop(a); err != nil {
		t.Fatal(err)
	}
	s, ok := readSettings(t, a.stateDir)
	if !ok || !wrote || !recordedFirst {
		t.Fatalf("recorded %v, quota written %v, recorded before it %v", ok, wrote, recordedFirst)
	}
	want := settingsFile{1, filepath.Clean(a.BasePath()), "/exports", "example.com/nfs"}
	if s != want {
		t.Errorf("settings = %+v, want %+v", s, want)
	}
	for _, p := range []string{"/exports/v", "/exports", "/elsewhere/v", "/exports-other/v"} {
		if got, used := pvpath.ToLocal(p, s.NFSServerPath, s.NFSBasePath), a.nfsPathToLocal(p); got.Path != used {
			t.Errorf("%s: recorded values give %s, the agent uses %s", p, got.Path, used)
		}
	}
	info, err := os.Stat(filepath.Join(a.stateDir, "agent-settings.json"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, %v", info.Mode(), err)
	}
}

func TestRun_RecordsNothing(t *testing.T) {
	cases := map[string]func(t *testing.T, a *QuotaAgent){
		"no state directory": func(_ *testing.T, a *QuotaAgent) { a.stateDir = "" },
		// The restore fails, so the start does.
		"recovery fails": func(t *testing.T, a *QuotaAgent) {
			writeFiles(t, map[string]string{a.projectsFile: "", filepath.Join(a.stateDir, "projects.pending"): "12:/d/a\n"})
			if err := os.Chmod(a.projectsFile, 0o444); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores the permission bits")
			}
			a := newEnforceFixture(t, quota.FSTypeXFS).a
			state := a.stateDir
			setup(t, a)
			_ = startAndStop(a)
			if _, ok := readSettings(t, state); ok {
				t.Error("settings were recorded")
			}
		})
	}
}

// A record that cannot be replaced must not outlive the settings it was made
// from, and never stops the agent.
func TestRun_DropsAStaleRecordItCannotReplace(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, a *QuotaAgent){
		"write fails": func(t *testing.T, a *QuotaAgent) {
			if err := os.Mkdir(filepath.Join(a.stateDir, "agent-settings.json.tmp"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFiles(t, map[string]string{filepath.Join(a.stateDir, "agent-settings.json.tmp", "x"): ""})
		},
		"a relative server path":                            func(_ *testing.T, a *QuotaAgent) { a.nfsServerPath = "exports" },
		"a server path that matches otherwise once cleaned": func(_ *testing.T, a *QuotaAgent) { a.nfsServerPath = "/srv/./exports" },
	} {
		t.Run(name, func(t *testing.T) {
			a := newEnforceFixture(t, quota.FSTypeXFS).a
			writeFiles(t, map[string]string{filepath.Join(a.stateDir, "agent-settings.json"): `{"version":1}`})
			setup(t, a)
			if err := startAndStop(a); err != nil {
				t.Fatalf("Run = %v", err)
			}
			if _, ok := readSettings(t, a.stateDir); ok {
				t.Error("the stale record is still there")
			}
		})
	}
}

// cleanup does not support btrfs.
func TestRecordSettings_NotForBtrfs(t *testing.T) {
	a := newEnforceFixture(t, quota.FSTypeBtrfs).a
	a.recordSettings()
	if _, ok := readSettings(t, a.stateDir); ok {
		t.Error("settings were recorded")
	}
}

// A value that JSON would alter is not recorded at all.
func TestRecordSettings_NotValidUTF8(t *testing.T) {
	for name, set := range map[string]func(a *QuotaAgent){
		"base path":        func(a *QuotaAgent) { a.nfsBasePath = "/data/\xff" },
		"server path":      func(a *QuotaAgent) { a.nfsServerPath = "/exports/\xff" },
		"provisioner name": func(a *QuotaAgent) { a.provisionerName = "example.com/\xff" },
	} {
		t.Run(name, func(t *testing.T) {
			a := newEnforceFixture(t, quota.FSTypeXFS).a
			writeFiles(t, map[string]string{filepath.Join(a.stateDir, "agent-settings.json"): `{"version":1}`})
			set(a)
			a.recordSettings()
			if s, ok := readSettings(t, a.stateDir); ok {
				t.Errorf("recorded %+v", s)
			}
		})
	}
}

// The warning says what cleanup will do: use a record that stayed, or need
// --path when there is none.
func TestRecordSettings_Warnings(t *testing.T) {
	for name, c := range map[string]struct {
		inTheWay   string // a directory there, not empty, makes the write fail
		want, lack string
	}{
		"no record left": {"agent-settings.json.tmp", "will need --path", "delete"},
		"record remains": {"agent-settings.json", "may use the old record; delete the file", "--path"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newEnforceFixture(t, quota.FSTypeXFS).a
			if err := os.Mkdir(filepath.Join(a.stateDir, c.inTheWay), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFiles(t, map[string]string{filepath.Join(a.stateDir, c.inTheWay, "x"): ""})
			var logs bytes.Buffer
			previous := slog.Default()
			t.Cleanup(func() { slog.SetDefault(previous) })
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			a.recordSettings()
			msg, _, _ := strings.Cut(logs.String(), " file=")
			if !strings.Contains(msg, c.want) || strings.Contains(msg, c.lack) {
				t.Errorf("log = %q", logs.String())
			}
		})
	}
}
