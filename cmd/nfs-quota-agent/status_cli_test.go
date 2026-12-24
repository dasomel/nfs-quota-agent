package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	ktesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// capture returns what f writes to *stream (os.Stdout or os.Stderr).
func capture(t *testing.T, stream **os.File, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := *stream
	*stream = w
	defer func() { *stream = old }()
	out := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		out <- string(b)
	}()
	f()
	_ = w.Close()
	return <-out
}

func useStatusClient(t *testing.T, client kubernetes.Interface) {
	t.Helper()
	old := newStatusClient
	t.Cleanup(func() { newStatusClient = old })
	newStatusClient = func(string) (kubernetes.Interface, error) { return client, nil }
}

// hookClient replaces PersistentVolumes().List with a function that sees the
// context, which the fake clientset's reactors do not.
type hookClient struct {
	kubernetes.Interface
	list func(context.Context) (*v1.PersistentVolumeList, error)
}

func (c hookClient) CoreV1() typedcorev1.CoreV1Interface {
	return hookCore{c.Interface.CoreV1(), c.list}
}

type hookCore struct {
	typedcorev1.CoreV1Interface
	list func(context.Context) (*v1.PersistentVolumeList, error)
}

func (c hookCore) PersistentVolumes() typedcorev1.PersistentVolumeInterface {
	return hookPVs{c.CoreV1Interface.PersistentVolumes(), c.list}
}

type hookPVs struct {
	typedcorev1.PersistentVolumeInterface
	list func(context.Context) (*v1.PersistentVolumeList, error)
}

func (c hookPVs) List(ctx context.Context, _ metav1.ListOptions) (*v1.PersistentVolumeList, error) {
	return c.list(ctx)
}

func nfsPV(name, path, st string) *v1.PersistentVolume {
	return &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{"nfs.io/quota-status": st}},
		Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{
			NFS: &v1.NFSVolumeSource{Path: path}}},
	}
}

func TestStatusIsSilentWithoutACluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	out := capture(t, &os.Stderr, func() { statusPVs("", "/data", "/export") })
	if out != "" {
		t.Errorf("stderr = %q", out)
	}
}

// A cluster is there (in-cluster config found) but the PVs cannot be listed.
func TestStatusWarnsWhenTheClusterRefuses(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumes"}, "",
			errors.New("RBAC: \x1b[2Jdenied"))
	})
	useStatusClient(t, client)
	out := capture(t, &os.Stderr, func() { statusPVs("", "/data", "/export") })
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, "apply status is not shown") ||
		!strings.Contains(out, "forbidden") || strings.Contains(out, "\x1b") {
		t.Errorf("stderr = %q", out)
	}
}

func TestStatusWarnsWhenTheListTimesOut(t *testing.T) {
	useStatusClient(t, hookClient{fake.NewSimpleClientset(), func(ctx context.Context) (*v1.PersistentVolumeList, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
			return nil, errors.New("never timed out")
		}
	}})
	old := statusPVTimeout
	t.Cleanup(func() { statusPVTimeout = old })
	statusPVTimeout = 50 * time.Millisecond
	out := capture(t, &os.Stderr, func() { statusPVs("", "/data", "/export") })
	if !strings.Contains(out, "apply status is not shown") || !strings.Contains(out, "deadline exceeded") {
		t.Errorf("stderr = %q", out)
	}
}

func TestStatusListDeadlineIsFiveSeconds(t *testing.T) {
	var left time.Duration
	useStatusClient(t, hookClient{fake.NewSimpleClientset(), func(ctx context.Context) (*v1.PersistentVolumeList, error) {
		if d, ok := ctx.Deadline(); ok {
			left = time.Until(d)
		}
		return &v1.PersistentVolumeList{}, nil
	}})
	statusPVs("", "/data", "/export")
	if left <= 4*time.Second || left > 5*time.Second {
		t.Errorf("deadline in %v, want 5s", left)
	}
}

func TestStatusWarnsOnceAboutBasenameMapping(t *testing.T) {
	useStatusClient(t, fake.NewSimpleClientset(
		nfsPV("a", "/other/pvc-a", "applied"), nfsPV("b", "/other/pvc-b", "applied"), nfsPV("c", "/data/pvc-c", "applied")))
	out := capture(t, &os.Stderr, func() { statusPVs("", "/data", "/export") })
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, "--nfs-server-path") {
		t.Errorf("stderr = %q", out)
	}
	useStatusClient(t, fake.NewSimpleClientset(nfsPV("c", "/data/pvc-c", "applied")))
	if out := capture(t, &os.Stderr, func() { statusPVs("", "/data", "/export") }); out != "" {
		t.Errorf("direct mapping warned: %q", out)
	}
}

// fakeDF answers the filesystem detection, so status runs on any machine.
type fakeDF struct{}

func (fakeDF) Run(name string, args ...string) ([]byte, error) {
	if name == "df" {
		return []byte("Filesystem Type\n/dev/x other\n"), nil
	}
	return nil, errors.New("not available in tests")
}

// The status command has to hand the PV data to the table, also when there is no
// directory to show it next to.
func TestStatusCommandShowsFailedVolumes(t *testing.T) {
	t.Cleanup(quota.SetCommandRunnerForTesting(fakeDF{}))
	useStatusClient(t, fake.NewSimpleClientset(nfsPV("pv-broken", "/data/gone", "failed")))
	out := capture(t, &os.Stdout, func() { runStatus([]string{"--path", t.TempDir()}) })
	for _, want := range []string{"gone", "FAILED", "EnforcementFailed", "Failed volumes:    1"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}
