package doctor

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

func TestBasePathMustBeAbsolute(t *testing.T) {
	f := newFixture(t, "xfs")
	t.Chdir(f.root)
	if err := os.Mkdir("-fcenable", 0o750); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"-fcenable", "export", "-x", ""} {
		f.opts.NFSBasePath = base
		r := f.run()
		want(t, r, "base-path", Fail, "absolute")
		if c := check(t, r, "base-path"); c.Fix == nil || !contains(*c.Fix, "--nfs-base-path") {
			t.Error("fix does not name the flag", c.Fix)
		}
		if len(f.runner.calls) != 0 {
			t.Error(base, f.runner.calls)
		}
	}
}

func serverPV(name, server, path string, csi bool) *v1.PersistentVolume {
	p := pv(name, path)
	p.Spec.NFS.Server = server
	if csi {
		p.Spec.NFS = nil
		p.Spec.CSI = &v1.CSIPersistentVolumeSource{Driver: "nfs.csi.k8s.io", VolumeAttributes: map[string]string{
			"server": server, "share": filepath.Dir(path), "subDir": filepath.Base(path)}}
	}
	return p
}

func TestServerPathSeveralServers(t *testing.T) {
	for _, csi := range []bool{false, true} {
		f := serverPathFixture(t)
		f.objects = append(f.objects, serverPV("a", "nfs-1", "/data/a", csi),
			serverPV("b", "nfs-2", "/data/gone", csi), serverPV("c", "nfs-3", "/other/gone2", csi))
		r := f.run()
		c := want(t, r, "server-path", Warn, "3 NFS servers", "nfs-1 (1)", "nfs-2 (1)", "nfs-3 (1)", "expected")
		if r.Failed() {
			t.Error("failed", c.Finding)
		}
	}
}

func TestServerPathMajorityNeedsTwoStrays(t *testing.T) {
	for _, tc := range []struct {
		paths  []string
		status Status
	}{
		{[]string{"/data/gone"}, Warn},
		{[]string{"/other/a"}, Warn},
		{[]string{"/data/gone", "/data/gone2"}, Fail},
		{[]string{"/other/a", "/other/b"}, Fail},
		{[]string{"/data/gone", "/data/gone2", "/data/a", "/data/b"}, Warn},
	} {
		want(t, serverPathFixture(t, tc.paths...).run(), "server-path", tc.status)
	}
}

// Only a path that does not exist counts as missing.
func TestStatErrorSkips(t *testing.T) {
	for _, id := range []string{"server-path", "btrfs-subvolumes"} {
		f := newFixture(t, "btrfs")
		f.write("export/file", "x")
		f.objects = append(f.objects, pv("a", "/data/file/below")) // ENOTDIR
		want(t, f.run(), id, Skipped, "not a directory", "root")
	}
}

func TestServerPathOutsideBaseIsNotADirectoryHere(t *testing.T) {
	f := serverPathFixture(t, "/data/../etc", "/data/a")
	want(t, f.run(), "server-path", Warn, "1 with no directory")
}

func TestBtrfsAPIErrorIsNotOK(t *testing.T) {
	f := newFixture(t, "btrfs")
	f.client = fake.NewClientset()
	f.client.PrependReactor("*", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "", errors.New("denied"))
	})
	want(t, f.run(), "btrfs-subvolumes", Skipped, "forbidden")
}

func TestTableSanitisesFix(t *testing.T) {
	fix := "run\x1b[31m this\nnow"
	var out bytes.Buffer
	err := WriteTable(&out, Report{Checks: []Check{{ID: "x", Status: Warn, Finding: "f", Fix: &fix}}})
	if err != nil || strings.Contains(out.String(), "\x1b") || strings.Count(out.String(), "\n") != 3 {
		t.Errorf("%v %q", err, out.String())
	}
}

func TestAPIRequestsTimeOut(t *testing.T) {
	old := apiTimeout
	apiTimeout = 100 * time.Millisecond
	t.Cleanup(func() { apiTimeout = old })
	hang := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(hang) })
	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	for name, check := range map[string]func(*run) Check{
		"server-path": (*run).serverPath, "node-label": (*run).nodeLabel,
	} {
		r := &run{ctx: context.Background(), baseOK: true,
			env: Env{Client: func() (kubernetes.Interface, error) { return client, nil }}}
		done := make(chan Check, 1)
		go func() { done <- check(r) }()
		select {
		case c := <-done:
			if c.Status != Skipped || !contains(c.Finding, "deadline") {
				t.Error(name, c)
			}
		case <-time.After(3 * time.Second):
			t.Fatal(name, "request without a timeout")
		}
	}
}

func TestExportOptionsOrderAndQuotes(t *testing.T) {
	for _, tc := range []struct {
		content string
		status  Status
		finding string
	}{
		{"\"/data/a#b\" *(no_root_squash)\n", Warn, "/data/a#b"},
		{"\"/data/a b\" *(no_root_squash) # note\n", Warn, "/data/a b"},
		{"/data *(no_root_squash,all_squash)\n", OK, "/data"},
		{"/data *(all_squash,no_root_squash)\n", OK, "/data"},
		{"/data -no_root_squash h(root_squash)\n", OK, "/data"},
		{"/data *(no_root_squash,root_squash)\n", OK, "/data"},
		{"/data *(root_squash,no_root_squash)\n", Warn, "no_root_squash"},
		{"/data -root_squash h(no_root_squash)\n", Warn, "no_root_squash"},
		{"/data -no_root_squash h(rw) i(root_squash)\n", Warn, "no_root_squash"},
		{"/data *(all_squash,no_all_squash,no_root_squash)\n", Warn, "no_root_squash"},
		{"/data *(all_squash,anonuid=0,anonuid=65534)\n", OK, "/data"},
		{"/data *(anonuid=0)\n", Warn, "anonuid=0"},
		{"/data *(rw, no_root_squash)\n", Warn, "no_root_squash"},
	} {
		f := newFixture(t, "ext4")
		f.write("etc/exports", tc.content)
		want(t, f.run(), "export-options", tc.status, tc.finding)
	}
}

func TestMappingDuplicatesAndNoEcho(t *testing.T) {
	const secret = "s3cr3t-token"
	for name, tc := range map[string]struct {
		projects, projid string
		finding          string
	}{
		"two paths for an id": {"7:$B/a\n7:$B/" + secret + "\n", "pv_a:7\n", "line 2 repeats"},
		"two names for an id": {"7:$B/a\n", "pv_a:7\n" + secret + ":7\n", "line 2 repeats"},
		"two ids for a name":  {"7:$B/a\n8:$B/b\n", "pv_a:7\npv_a:8\n", "line 2 repeats"},
		"inconsistent":        {"7:/" + secret + "\n", secret + ":9\n", "no matching"},
		"outside":             {"7:/" + secret + "\n", "pv_a:7\n", "outside"},
		"wrong file":          {"apiVersion: v1\ntoken: " + secret + "\nclient-key-data " + secret + "\n", "", "line 3"},
	} {
		f := newFixture(t, "xfs")
		f.write("etc/projects", expand(tc.projects, f.base))
		f.write("etc/projid", tc.projid)
		r := f.run()
		want(t, r, "mapping-files", Warn, tc.finding)
		var out bytes.Buffer
		if err := WriteJSON(&out, r); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), secret) {
			t.Error(name, "file content echoed", check(t, r, "mapping-files").Finding)
		}
	}
	// An identical line twice changes nothing.
	f := newFixture(t, "xfs")
	f.write("etc/projects", expand("7:$B/a\n7:$B/a\n", f.base))
	f.write("etc/projid", "pv_a:7\npv_a:7\n")
	want(t, f.run(), "mapping-files", OK, "1 project")
}

func TestMappingNotComparedWithABadBasePath(t *testing.T) {
	f := newFixture(t, "xfs")
	f.write("etc/projects", "7:/elsewhere/a\n")
	f.write("etc/projid", "pv_a:7\n")
	f.opts.NFSBasePath = filepath.Join(f.root, "nope")
	want(t, f.run(), "mapping-files", OK)
}

func TestMappingFileTypeAndSize(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, path string){
		"fifo": func(t *testing.T, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"directory": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o750); err != nil {
				t.Fatal(err)
			}
		},
		"device behind a link": func(t *testing.T, path string) {
			if err := os.Symlink("/dev/null", path); err != nil {
				t.Fatal(err)
			}
		},
		"oversize": func(t *testing.T, path string) {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, 16<<20+1); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for _, file := range []string{"projects", "projid"} {
			t.Run(name+" "+file, func(t *testing.T) {
				f := newFixture(t, "xfs")
				path := filepath.Join(f.root, "etc", file)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				setup(t, path)
				done := make(chan Report, 1)
				go func() { done <- f.run() }()
				select {
				case r := <-done:
					c := want(t, r, "mapping-files", Fail, path, "not read")
					if contains(c.Finding, "inconsisten") || contains(c.Finding, "unfinished") {
						t.Error("content was examined", c.Finding)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("blocked")
				}
			})
		}
	}
	// A link to a regular file is read, and a file at the cap is allowed.
	f := newFixture(t, "xfs")
	f.write("real", "7:"+f.base+"/a\n")
	f.write("etc/projid", "pv_a:7\n")
	if err := os.Remove(f.opts.ProjectsFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.root, "real"), f.opts.ProjectsFile); err != nil {
		t.Fatal(err)
	}
	want(t, f.run(), "mapping-files", OK, "1 project")
	if err := os.Truncate(filepath.Join(f.root, "real"), 16<<20); err != nil {
		t.Fatal(err)
	}
	if c := check(t, f.run(), "mapping-files"); contains(c.Finding, "not read") {
		t.Error(c.Finding)
	}
}
