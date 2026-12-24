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
