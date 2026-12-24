package ui

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
)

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

func hooked(list func(context.Context) (*v1.PersistentVolumeList, error)) *Server {
	return &Server{nfsServerPath: "/export", basePath: "/export",
		client: hookClient{fake.NewSimpleClientset(), list}}
}

// callConcurrently returns how many of n listPVInfo calls reported success, and
// how long all of them took.
func callConcurrently(srv *Server, n int) (int, time.Duration) {
	var ok atomic.Int32
	var wg sync.WaitGroup
	start := time.Now()
	for range n {
		wg.Go(func() {
			if _, available := srv.listPVInfo(context.Background()); available {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	return int(ok.Load()), time.Since(start)
}

func TestConcurrentCallersShareOnePVList(t *testing.T) {
	for name, listErr := range map[string]error{"success": nil, "error": errors.New("forbidden")} {
		t.Run(name, func(t *testing.T) {
			var lists atomic.Int32
			srv := hooked(func(context.Context) (*v1.PersistentVolumeList, error) {
				lists.Add(1)
				time.Sleep(200 * time.Millisecond)
				return &v1.PersistentVolumeList{}, listErr
			})
			ok, took := callConcurrently(srv, 8)
			if lists.Load() != 1 || took > 600*time.Millisecond {
				t.Errorf("lists = %d, took %v; want 1 List and about 200ms", lists.Load(), took)
			}
			want := 8
			if listErr != nil {
				want = 0
			}
			if ok != want {
				t.Errorf("%d callers got a listing, want %d", ok, want)
			}
		})
	}
}

func TestPVListHasADeadlineAndSurvivesItsFirstCaller(t *testing.T) {
	type seen struct {
		left time.Duration
		err  error
	}
	got := make(chan seen, 1)
	ctx, cancel := context.WithCancel(context.Background())
	srv := hooked(func(c context.Context) (*v1.PersistentVolumeList, error) {
		deadline, ok := c.Deadline()
		s := seen{}
		if ok {
			s.left = time.Until(deadline)
		}
		cancel() // the request that started the List goes away
		time.Sleep(20 * time.Millisecond)
		s.err = c.Err()
		got <- s
		return &v1.PersistentVolumeList{}, nil
	})
	srv.listPVInfo(ctx)
	s := <-got
	if s.left <= 4*time.Second || s.left > 5*time.Second {
		t.Errorf("List deadline in %v, want 5s", s.left)
	}
	if s.err != nil {
		t.Errorf("the shared List was cancelled with its first caller: %v", s.err)
	}
}

func TestPVListTimeoutEndsAHungList(t *testing.T) {
	srv := hooked(func(ctx context.Context) (*v1.PersistentVolumeList, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	srv.pvTimeout = 100 * time.Millisecond
	ok, took := callConcurrently(srv, 8)
	if ok != 0 || took > time.Second {
		t.Errorf("ok = %d, took %v; want 0 after about 100ms", ok, took)
	}
}

// A request that gives up does not wait for the List.
func TestPVListWaiterLeavesWithItsRequest(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	srv := hooked(func(context.Context) (*v1.PersistentVolumeList, error) {
		<-release
		return &v1.PersistentVolumeList{}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, ok := srv.listPVInfo(ctx); ok {
		t.Error("a cancelled request reported a listing")
	}
}
