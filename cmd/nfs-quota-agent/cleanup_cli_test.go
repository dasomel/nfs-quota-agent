package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

type recordingRunner struct{ calls *[]string }

func (r recordingRunner) Run(name string, args ...string) ([]byte, error) {
	*r.calls = append(*r.calls, name+" "+strings.Join(args, " "))
	if name == "df" {
		return []byte("Filesystem Type\n/dev/x xfs\n"), nil
	}
	return nil, nil
}

// A correct cleanup invocation still reaches the cluster and the filesystem
// with the options as given.
func TestCleanupCorrectInvocationRuns(t *testing.T) {
	var requests, calls []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"PersistentVolumeList","apiVersion":"v1","items":[]}`))
	}))
	t.Cleanup(api.Close)
	t.Cleanup(quota.SetCommandRunnerForTesting(recordingRunner{&calls}))

	dir := t.TempDir()
	files := map[string]string{
		"projects": "", "projid": "",
		"kubeconfig": "apiVersion: v1\nkind: Config\ncurrent-context: c\n" +
			"clusters: [{name: c, cluster: {server: " + api.URL + "}}]\n" +
			"contexts: [{name: c, context: {cluster: c, user: u}}]\nusers: [{name: u, user: {}}]\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out := capture(t, &os.Stdout, func() {
		dispatch("cleanup", []string{
			"--path", dir, "--kubeconfig", filepath.Join(dir, "kubeconfig"),
			"--projects-file", filepath.Join(dir, "projects"), "--projid-file", filepath.Join(dir, "projid"),
			"--state-dir=", "--dry-run=false", "--force",
		})
	})
	if !strings.Contains(out, "Mode: LIVE") || !strings.Contains(out, "Path: "+dir+"\n") {
		t.Errorf("out = %q", out)
	}
	if !slices.Contains(requests, "GET /api/v1/persistentvolumes") {
		t.Errorf("requests = %q", requests)
	}
	if len(calls) == 0 || !strings.HasPrefix(calls[0], "df ") {
		t.Errorf("calls = %q", calls)
	}
}

// A flag counts as given only when it is on the command line: the others take
// what the agent recorded, although each has a default.
func TestCleanupTellsGivenFlagsFromDefaults(t *testing.T) {
	var calls []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"PersistentVolumeList","apiVersion":"v1","items":[]}`))
	}))
	t.Cleanup(api.Close)
	t.Cleanup(quota.SetCommandRunnerForTesting(recordingRunner{&calls}))

	dir := t.TempDir()
	for name, content := range map[string]string{
		"projects": "", "projid": "",
		"agent-settings.json": `{"version":1,"nfsBasePath":"` + dir + `","nfsServerPath":"/srv","provisionerName":"example.com/p"}`,
		"kubeconfig": "apiVersion: v1\nkind: Config\ncurrent-context: c\n" +
			"clusters: [{name: c, cluster: {server: " + api.URL + "}}]\n" +
			"contexts: [{name: c, context: {cluster: c, user: u}}]\nusers: [{name: u, user: {}}]\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	common := []string{
		"--kubeconfig", filepath.Join(dir, "kubeconfig"), "--state-dir", dir,
		"--projects-file", filepath.Join(dir, "projects"), "--projid-file", filepath.Join(dir, "projid"),
	}
	out := capture(t, &os.Stdout, func() { dispatch("cleanup", common) })
	for _, want := range []string{
		"Path: " + dir + " (from the agent's settings)",
		"NFS server path: /srv (from the agent's settings)",
		"Provisioner name: example.com/p (from the agent's settings)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in %q", want, out)
		}
	}
	// The defaults' own values, typed: given, so they differ from the record.
	out = capture(t, &os.Stdout, func() {
		dispatch("cleanup", append(slices.Clone(common), "--path=/data", "--nfs-server-path=/data",
			"--provisioner-name=cluster.local/nfs-subdir-external-provisioner"))
	})
	for _, want := range []string{"REFUSED", `--path is "/data"`, `--nfs-server-path is "/data"`, `--provisioner-name is "cluster.local`} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in %q", want, out)
		}
	}
}
