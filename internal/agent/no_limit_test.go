package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// The effective limit of a volume, that of the project ID its directory
// carries, across the ways a directory reaches a new size (D52).

// KiB sizes: what the new volume asks, what is written, the earlier limit.
const (
	newSize = int64(100)
	overNew = int64(200)
	oldSize = int64(400)
)

// kernelSim is project quotas: an ID per directory, a limit per ID, and as the
// usage of an ID the data of the directories that carry it.
type kernelSim struct {
	t      *testing.T
	a      *QuotaAgent
	client *fake.Clientset
	tags   map[string]uint32
	limits map[uint32]int64 // KiB
	data   map[string]int64 // KiB
	events *events.Fake
	logs   *bytes.Buffer
	writes []string // limit and tagging commands
	uid    int

	// fail, when set, replaces a report's answer.
	fail func(name string, args []string) ([]byte, error, bool)
}

func (k *kernelSim) used(id uint32) (n int64) {
	for p, tag := range k.tags {
		if tag == id {
			n += k.data[p]
			if k.a.fsType == quota.FSTypeExt4 {
				n += 4 // an ext4 directory has a block of its own
			}
		}
	}
	return n
}

func (k *kernelSim) ids() (ids []uint32) {
	for id := range k.limits {
		ids = append(ids, id)
	}
	for _, id := range k.tags {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	return slices.DeleteFunc(ids, func(id uint32) bool { return id == 0 })
}

func simID(s string) uint32 { n, _ := strconv.ParseUint(s, 10, 32); return uint32(n) }

func (k *kernelSim) run(name string, args ...string) ([]byte, error) {
	if k.fail != nil {
		if out, err, failed := k.fail(name, args); failed {
			return out, err
		}
	}
	var sb strings.Builder
	switch name {
	case "findmnt":
		return []byte(k.a.fsType + "\n"), nil
	case "setquota":
		k.writes = append(k.writes, strings.Join(args, " "))
		k.limits[simID(args[1])], _ = strconv.ParseInt(args[3], 10, 64)
	case "chattr":
		k.writes = append(k.writes, strings.Join(args, " "))
		k.tags[args[len(args)-1]] = simID(args[len(args)-2])
	case "repquota":
		sb.WriteString("*** Report for project quotas on device /dev/x\nProject used soft hard grace used soft hard grace\n------\n#0 -- 20 0 0 0 0 0\n")
		for _, id := range k.ids() {
			// Without -v a project that uses nothing is left out.
			if slices.Contains(args, "-v") || k.used(id) != 0 {
				fmt.Fprintf(&sb, "#%d -- %d 0 %d 0 0 0\n", id, k.used(id), k.limits[id])
			}
		}
		sb.WriteString("\n\n")
		return []byte(sb.String()), nil
	case "xfs_quota":
		if args[0] == "-V" {
			return []byte("xfs_quota version 6"), nil
		}
		command := args[2]
		if args[1] == "-f" { // state -p
			command = args[3]
		}
		fields := strings.Fields(command)
		switch fields[0] {
		case "limit":
			k.writes = append(k.writes, command)
			n, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(fields[2], "bhard="), "k"), 10, 64)
			k.limits[simID(fields[3])] = n
		case "project":
			k.writes = append(k.writes, command)
			k.tags[fields[3]] = simID(fields[4])
		case "report":
			sb.WriteString("Project ID   Used   Soft   Hard   Warn/Grace\n")
			for _, id := range k.ids() {
				if i := strings.Index(command, "-L "); i >= 0 && simID(strings.Fields(command[i:])[1]) != id {
					continue
				}
				fmt.Fprintf(&sb, "#%d %d 0 %d 00 [------]\n", id, k.used(id), k.limits[id])
			}
			return []byte(sb.String()), nil
		default:
			return []byte(xfsStateOutput("ON")), nil
		}
	}
	return nil, nil
}

func newKernelSim(t *testing.T, fsType string) *kernelSim {
	t.Helper()
	k := &kernelSim{t: t, tags: map[string]uint32{}, limits: map[uint32]int64{}, data: map[string]int64{},
		events: events.NewFake(time.Hour), logs: &bytes.Buffer{}}
	withFakeRunner(t, &fakeRunner{fn: k.run})
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(k.logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	k.client = fake.NewSimpleClientset()
	k.a = newTestAgentWithDirs(k.client, t.TempDir(), t.TempDir())
	mappings := t.TempDir()
	k.a.SetProjectsFile(filepath.Join(mappings, "projects"))
	k.a.SetProjidFile(filepath.Join(mappings, "projid"))
	writeEmptyProjectMappings(t, k.a)
	k.a.fsType = fsType
	k.a.SetProcessAllNFS(true)
	k.a.SetEventRecorder(k.events)
	k.readTags()
	return k
}

func (k *kernelSim) readTags() {
	k.t.Cleanup(quota.SetProjectIDReaderForTesting(func(p string) (uint32, error) { return k.tags[p], nil }))
}

func (k *kernelSim) dir(rel string) string { return filepath.Join(k.a.nfsBasePath, rel) }

// effective is the limit of the ID rel carries, 0 for none.
func (k *kernelSim) effective(rel string) int64 {
	if id := k.tags[k.dir(rel)]; id != 0 {
		return k.limits[id]
	}
	return 0
}

func (k *kernelSim) mkdir(rel string) {
	k.t.Helper()
	if err := os.MkdirAll(k.dir(rel), 0o755); err != nil {
		k.t.Fatal(err)
	}
}

func (k *kernelSim) write(rel string, kib int64) {
	k.t.Helper()
	if err := os.WriteFile(filepath.Join(k.dir(rel), "f"), make([]byte, kib<<10), 0o644); err != nil {
		k.t.Fatal(err)
	}
	k.data[k.dir(rel)] = kib
}

// remove is what a provisioner's delete does.
func (k *kernelSim) remove(rel string) {
	k.t.Helper()
	if err := os.RemoveAll(k.dir(rel)); err != nil {
		k.t.Fatal(err)
	}
	delete(k.tags, k.dir(rel))
	delete(k.data, k.dir(rel))
}

func (k *kernelSim) archive(rel string) {
	k.t.Helper()
	from, to := k.dir(rel), k.dir("archived-"+rel)
	if err := os.Rename(from, to); err != nil {
		k.t.Fatal(err)
	}
	k.tags[to], k.data[to] = k.tags[from], k.data[from]
	delete(k.tags, from)
	delete(k.data, from)
}

func (k *kernelSim) pv(name, rel string, kib int64) {
	k.t.Helper()
	k.uid++
	pv := newBoundPV(name, "/exports/"+rel, 1)
	pv.UID = types.UID(fmt.Sprintf("u%d", k.uid))
	pv.Spec.Capacity[v1.ResourceStorage] = *resource.NewQuantity(kib<<10, resource.BinarySI)
	if _, err := k.client.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{}); err != nil {
		k.t.Fatal(err)
	}
}

// del deletes the PV; seen: the watch delivers it.
func (k *kernelSim) del(name string, seen bool) {
	k.t.Helper()
	pv := k.get(name)
	if err := k.client.CoreV1().PersistentVolumes().Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		k.t.Fatal(err)
	}
	if seen {
		k.a.forgetAppliedQuotaForPV(pv)
	}
}

func (k *kernelSim) get(name string) *v1.PersistentVolume {
	k.t.Helper()
	pv, err := k.client.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		k.t.Fatal(err)
	}
	return pv
}

func (k *kernelSim) attempt(name string, unknown bool) error {
	return k.a.ensureQuotaWith(context.Background(), k.get(name), 0, &policyAttempt{unknown: unknown})
}

func (k *kernelSim) sync() {
	k.t.Helper()
	if err := k.a.syncAllQuotas(context.Background()); err != nil {
		k.t.Fatal(err)
	}
}

// pass is the watch path's attempt and, where the policy can be read, a full
// sync.
func (k *kernelSim) pass(name string, unknown bool) error {
	err := k.attempt(name, unknown)
	if !unknown {
		k.sync()
	}
	return err
}

func (k *kernelSim) dropLines() { writeEmptyProjectMappings(k.t, k.a) }

func (k *kernelSim) oldID() uint32 { return k.a.hashProjectName("pv_o") }

// newProcess restarts the agent over the same kernel, files and cluster.
func (k *kernelSim) newProcess() {
	k.t.Helper()
	old := k.a
	k.a = newTestAgentWithDirs(k.client, old.nfsBasePath, old.stateDir)
	k.a.SetProjectsFile(old.projectsFile)
	k.a.SetProjidFile(old.projidFile)
	k.a.fsType = old.fsType
	k.a.SetProcessAllNFS(true)
	k.a.SetEventRecorder(k.events)
	k.readTags() // newTestAgentWithDirs set its own
	if err := k.a.loadProjects(); err != nil {
		k.t.Fatal(err)
	}
	k.a.primeAppliedQuotasFromDiskOnce()
}

// nested puts kib below a subdirectory of rel, where the start-up snapshot
// does not count it for rel.
func (k *kernelSim) nested(rel string, kib int64) {
	k.t.Helper()
	k.mkdir(rel + "/sub")
	k.write(rel+"/sub", kib)
	delete(k.data, k.dir(rel+"/sub"))
	k.data[k.dir(rel)] = kib
}

func (k *kernelSim) walkNeverEnds() {
	k.a.usageWalk = func(context.Context, string) (uint64, error) { return 0, context.DeadlineExceeded }
}

// first is an earlier volume "o" on x, applied, holding kib.
func (k *kernelSim) first(kib int64) {
	k.t.Helper()
	k.mkdir("x")
	k.pv("o", "x", oldSize)
	k.sync()
	if k.effective("x") != oldSize {
		k.t.Fatalf("setup: not applied: %v %v", k.tags, k.limits)
	}
	k.write("x", kib)
}

type dirState struct {
	name     string
	pv, rel  string // the volume and directory judged
	setup    func(k *kernelSim)
	limit    int64 // effective limit under a readable policy
	unknown  int64 // and under an unreadable one; ext4 and XFS unless xfsUnk
	xfsUnk   int64
	refusal  error // under a readable policy
	reported bool  // the limit set is below the data
}

var dirStates = []dirState{
	{name: "new directory holding more", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) { k.mkdir("x"); k.write("x", overNew); k.pv("n", "x", newSize) }},
	// Data there at the start gets the limit as well (D54).
	{name: "data seen at start-up", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.mkdir("x")
			k.write("x", overNew)
			k.a.primeAppliedQuotasFromDiskOnce()
			k.pv("n", "x", newSize)
		}},
	{name: "data seen at start-up, restarted", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("n", "x", newSize)
			k.newProcess()
		}},
	// What an earlier version refused (#90) is set after the upgrade.
	{name: "refused before an upgrade", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("n", "x", newSize)
			pv := k.get("n")
			pv.Annotations = map[string]string{AnnotationQuotaStatus: QuotaStatusFailed}
			if _, err := k.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
				k.t.Fatal(err)
			}
			k.newProcess()
		}},
	{name: "data seen at start-up, limit in force, restarted", pv: "n", rel: "x", limit: oldSize, unknown: oldSize, xfsUnk: oldSize, refusal: errUnsafeShrink,
		setup: func(k *kernelSim) {
			k.first(overNew)
			k.del("o", true)
			k.pv("n", "x", newSize)
			k.newProcess()
		}},
	{name: "removed and made again, old lines", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.first(50)
			k.remove("x")
			k.del("o", true)
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("n", "x", newSize)
		}},
	{name: "removed and made again, data fits", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize,
		setup: func(k *kernelSim) {
			k.first(50)
			k.remove("x")
			k.del("o", true)
			k.mkdir("x")
			k.write("x", 10)
			k.pv("n", "x", newSize)
		}},
	// XFS keeps reporting the old limit, which no line places: it may be the
	// directory's, so an unreadable policy keeps everything as it is.
	{name: "removed and made again, lines removed", pv: "n", rel: "x", limit: newSize, unknown: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.first(50)
			k.remove("x")
			k.del("o", true)
			k.dropLines()
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("n", "x", newSize)
		}},
	{name: "another directory at the path, empty", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize,
		setup: func(k *kernelSim) {
			k.first(overNew)
			k.archive("x")
			k.del("o", true)
			k.mkdir("x")
			k.pv("n", "x", newSize)
		}},
	{name: "another directory at the path, holding more", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.first(50)
			k.archive("x")
			k.del("o", true)
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("n", "x", newSize)
		}},
	{name: "retained, old limit in force", pv: "n", rel: "x", limit: oldSize, unknown: oldSize, xfsUnk: oldSize, refusal: errUnsafeShrink,
		setup: func(k *kernelSim) { k.first(overNew); k.del("o", true); k.pv("n", "x", newSize) }},
	{name: "retained, limit lifted, old lines", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.first(overNew)
			k.del("o", true)
			k.limits[k.oldID()] = 0
			k.pv("n", "x", newSize)
		}},
	{name: "retained, old limit in force, lines removed", pv: "n", rel: "x", limit: oldSize, unknown: oldSize, xfsUnk: oldSize, refusal: errUnsafeShrink,
		setup: func(k *kernelSim) { k.first(overNew); k.del("o", true); k.dropLines(); k.pv("n", "x", newSize) }},
	{name: "cleaned up, data over", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.first(overNew)
			k.del("o", true)
			k.dropLines()
			k.limits[k.oldID()] = 0
			k.pv("n", "x", newSize)
		}},
	{name: "cleaned up, data fits", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize,
		setup: func(k *kernelSim) {
			k.first(50)
			k.del("o", true)
			k.dropLines()
			k.limits[k.oldID()] = 0
			k.pv("n", "x", newSize)
		}},
	{name: "cleaned up, walk never ends", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize,
		setup: func(k *kernelSim) {
			k.first(50)
			k.del("o", true)
			k.dropLines()
			k.limits[k.oldID()] = 0
			k.pv("n", "x", newSize)
			k.walkNeverEnds()
		}},
	{name: "made again, walk never ends", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize,
		setup: func(k *kernelSim) {
			k.first(50)
			k.remove("x")
			k.del("o", true)
			k.mkdir("x")
			k.write("x", 10)
			k.pv("n", "x", newSize)
			k.walkNeverEnds()
		}},
	{name: "inside a living volume with a limit", pv: "n", rel: "p/c", limit: oldSize, unknown: oldSize, xfsUnk: oldSize, refusal: errUnsafeShrink,
		setup: func(k *kernelSim) {
			k.mkdir("p")
			k.pv("o", "p", oldSize)
			k.sync()
			k.mkdir("p/c")
			k.tags[k.dir("p/c")] = k.tags[k.dir("p")]
			k.write("p/c", overNew)
			k.pv("n", "p/c", newSize)
		}},
	{name: "inside a directory whose ID has no limit", pv: "n", rel: "p/c", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.mkdir("p/c")
			k.tags[k.dir("p")], k.tags[k.dir("p/c")] = 4242, 4242
			k.write("p/c", overNew)
			k.pv("n", "p/c", newSize)
		}},
	{name: "deletion missed, made again", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.first(50)
			k.remove("x")
			k.del("o", false)
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("n", "x", newSize)
		}},
	{name: "deletion missed, lines removed", pv: "n", rel: "x", limit: newSize, unknown: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.first(50)
			k.remove("x")
			k.del("o", false)
			k.dropLines()
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("n", "x", newSize)
		}},
	{name: "lines removed by hand after an attempt", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.first(50)
			k.remove("x")
			k.del("o", true)
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("n", "x", newSize)
			_ = k.attempt("n", false)
			k.dropLines()
		}},
	// Seen at start-up, with a limit then: no case for #90.
	{name: "limit lifted since the start", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.first(overNew)
			k.newProcess()
			k.del("o", false)
			k.limits[k.oldID()] = 0
			k.pv("n", "x", newSize)
		}},
	{name: "retained, same size again", pv: "n", rel: "x", limit: oldSize, unknown: oldSize, xfsUnk: oldSize,
		setup: func(k *kernelSim) { k.first(overNew); k.del("o", true); k.pv("n", "x", oldSize) }},
	{name: "seen with a limit at start-up, another directory since", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize,
		setup: func(k *kernelSim) {
			k.first(overNew)
			k.newProcess()
			k.sync()
			k.archive("x")
			k.del("o", true)
			k.mkdir("x")
			k.pv("n", "x", newSize)
		}},
	{name: "seen with a limit at start-up, another directory since, deletion missed", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.first(overNew)
			k.newProcess()
			k.sync()
			k.archive("x")
			k.del("o", false)
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("n", "x", newSize)
		}},
	{name: "seen with a limit at start-up, deleted before the first sync", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize,
		setup: func(k *kernelSim) {
			k.first(overNew)
			k.newProcess()
			k.archive("x")
			k.del("o", true)
			k.mkdir("x")
			k.pv("n", "x", newSize)
		}},
	{name: "seen without a limit at start-up, given one, another directory since", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize,
		setup: func(k *kernelSim) {
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("o", "x", oldSize)
			k.sync()
			k.archive("x")
			k.del("o", true)
			k.mkdir("x")
			k.pv("n", "x", newSize)
		}},
	{name: "seen without a limit at start-up, given one, lifted since", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("o", "x", oldSize)
			k.sync()
			k.del("o", true)
			k.limits[k.oldID()] = 0
			k.pv("n", "x", newSize)
		}},
	{name: "refused at start-up, another directory since", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("o", "x", newSize)
			k.sync()
			k.archive("x")
			k.del("o", true)
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("n", "x", newSize)
		}},
	// o applies newSize at start-up (D54) and leaves that limit in force; n
	// is refused over the retained data that exceeds it.
	{name: "set at start-up, retained", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, refusal: errUnsafeShrink,
		setup: func(k *kernelSim) {
			k.mkdir("x")
			k.write("x", overNew)
			k.pv("o", "x", newSize)
			k.sync()
			k.del("o", true)
			k.pv("n", "x", newSize)
		}},
	{name: "ID without a limit at start-up, data in subdirectories", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.nested("x", overNew)
			k.tags[k.dir("x")] = 4242
			k.a.primeAppliedQuotasFromDiskOnce()
			k.pv("n", "x", newSize)
		}},
	{name: "ID without a limit at start-up, data in subdirectories, restarted", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.nested("x", overNew)
			k.tags[k.dir("x")] = 4242
			k.pv("n", "x", newSize)
			k.newProcess()
		}},
	{name: "ID with a limit at start-up, data in subdirectories", pv: "n", rel: "x", limit: oldSize, unknown: oldSize, xfsUnk: oldSize, refusal: errUnsafeShrink,
		setup: func(k *kernelSim) {
			k.nested("x", overNew)
			k.tags[k.dir("x")], k.limits[4242] = 4242, oldSize
			k.pv("n", "x", newSize)
			k.newProcess()
		}},
	{name: "ID without a limit, data in subdirectories, made since", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.a.primeAppliedQuotasFromDiskOnce()
			k.nested("x", overNew)
			k.tags[k.dir("x")] = 4242
			k.pv("n", "x", newSize)
		}},
	{name: "limit lifted before start-up, old lines, data in subdirectories", pv: "n", rel: "x", limit: newSize, unknown: newSize, xfsUnk: newSize, reported: true,
		setup: func(k *kernelSim) {
			k.first(0)
			k.nested("x", overNew)
			k.del("o", true)
			k.limits[k.oldID()] = 0
			k.newProcess()
			k.pv("n", "x", newSize)
		}},
	// Unreadable, the policy gives no size: what this process set before is
	// still its record, and nothing is asked of the new directory.
	{name: "same volume made again, lowered", pv: "o", rel: "x", limit: newSize,
		setup: func(k *kernelSim) {
			k.first(50)
			k.remove("x")
			k.mkdir("x")
			k.write("x", 10)
			setCapacity(k.t, k.a, "o", newSize<<10)
		}},
}

func TestEffectiveLimitByDirectoryState(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		for _, unknown := range []bool{false, true} {
			for _, c := range dirStates {
				t.Run(fmt.Sprintf("%s/unknown=%v/%s", fsType, unknown, c.name), func(t *testing.T) {
					k := newKernelSim(t, fsType)
					c.setup(k)
					want := c.limit
					if unknown {
						want = c.unknown
						if fsType == quota.FSTypeXFS {
							want = c.xfsUnk
						}
					}
					var err error
					for range 4 {
						err = k.pass(c.pv, unknown)
					}
					if got := k.effective(c.rel); got != want {
						t.Fatalf("effective limit %d KiB, want %d: %v", got, want, err)
					}
					if !unknown && !errors.Is(err, c.refusal) {
						t.Fatalf("err = %v, want %v", err, c.refusal)
					}
					status := k.get(c.pv).Annotations[AnnotationQuotaStatus]
					if !unknown && (status == QuotaStatusApplied) != (c.refusal == nil) {
						t.Fatalf("status = %q", status)
					}
					// Settled: nothing more is written.
					settled := len(k.writes)
					for range 5 {
						_ = k.pass(c.pv, unknown)
					}
					if len(k.writes) != settled || k.effective(c.rel) != want {
						t.Fatalf("limit %d, written after settling: %q", k.effective(c.rel), k.writes[settled:])
					}
					if !unknown && c.reported {
						if k.events.Count(c.pv, events.UsageAboveLimit) != 1 || !strings.Contains(k.logs.String(), "Quota limit applied below current usage") {
							t.Fatalf("usage above the limit not reported:\n%s", k.logs.String())
						}
					}
				})
			}
		}
	}
}

func forBothFS(t *testing.T, test func(t *testing.T, k *kernelSim)) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		t.Run(fsType, func(t *testing.T) { test(t, newKernelSim(t, fsType)) })
	}
}

// The ID follows the PV name. Where it is limited and holds more than the new
// size elsewhere, setting that size would lower it below that data.
func TestLimitOfTheSameIDElsewhereIsNotLowered(t *testing.T) {
	for name, setup := range map[string]func(k *kernelSim) (old string){
		"volume of the same name at a new path": func(k *kernelSim) string {
			k.first(overNew)
			k.del("o", true)
			k.mkdir("y")
			k.pv("o", "y", newSize)
			return "x"
		},
	} {
		t.Run(name, func(t *testing.T) {
			forBothFS(t, func(t *testing.T, k *kernelSim) {
				old := setup(k)
				var err error
				for range 4 {
					err = k.pass("o", false)
				}
				if !errors.Is(err, errUnsafeShrink) || k.effective(old) != oldSize {
					t.Fatalf("limit of %s = %d, err %v", old, k.effective(old), err)
				}
			})
		})
	}
}

// The claim also names another path, under the ID the new name had before.
// Its lines go but not its limit; one inside the directory would be moved by
// the apply, so it is judged as before.
func TestOtherPathOfTheClaimKeepsItsLimit(t *testing.T) {
	for name, nested := range map[string]bool{"beside the directory": false, "inside it": true} {
		t.Run(name, func(t *testing.T) {
			forBothFS(t, func(t *testing.T, k *kernelSim) {
				other := "z"
				if nested {
					other = "x/z"
				}
				k.first(10)
				k.del("o", true)
				k.tags[k.dir("x")] = 0 // x is under no limit
				k.mkdir(other)
				before := k.a.hashProjectName("pv_n") + 1
				k.tags[k.dir(other)], k.limits[before] = before, oldSize
				k.write(other, overNew)
				for file, line := range map[string]string{
					k.a.projectsFile: fmt.Sprintf("%d:%s\n", before, k.dir(other)),
					k.a.projidFile:   fmt.Sprintf("pv_n:%d\n", before),
				} {
					data, err := os.ReadFile(file)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(file, append(data, line...), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				k.pv("n", "x", newSize)
				for range 4 {
					_ = k.pass("n", false)
				}
				want := newSize
				if nested {
					want = 0
				}
				if k.effective("x") != want || k.effective(other) != oldSize {
					t.Fatalf("x = %d, want %d; %s = %d\n%s", k.effective("x"), want, other, k.effective(other), k.logs.String())
				}
			})
		})
	}
}

// Another Bound PV on the directory: as before, also with no limit on it.
func TestNoLimitBesideAnotherBoundPV(t *testing.T) {
	forBothFS(t, func(t *testing.T, k *kernelSim) {
		k.mkdir("x")
		k.tags[k.dir("x")] = 4242
		k.write("x", overNew)
		k.pv("o", "x", newSize)
		k.pv("n", "x", newSize)
		for range 4 {
			_ = k.pass("n", false)
		}
		if k.effective("x") != 0 || len(k.writes) != 0 {
			t.Fatalf("written %q", k.writes)
		}
	})
}

// A limit that cannot be determined refuses as before.
func TestUndeterminedLimitRefuses(t *testing.T) {
	byID := func(name string, args []string) bool {
		return name == "repquota" && slices.Contains(args, "-v") ||
			name == "xfs_quota" && len(args) > 2 && strings.Contains(args[2], "-L ")
	}
	lifted := func(k *kernelSim) {
		k.first(overNew)
		k.del("o", true)
		k.limits[k.oldID()] = 0
		k.pv("n", "x", newSize)
	}
	for name, fail := range map[string]func(k *kernelSim){
		"report fails": func(k *kernelSim) {
			k.fail = func(n string, args []string) ([]byte, error, bool) {
				return nil, errors.New("exit status 1"), byID(n, args)
			}
		},
		"report states a failure or stops short": func(k *kernelSim) {
			k.fail = func(n string, args []string) ([]byte, error, bool) {
				out := "XFS_GETQUOTA: Operation not permitted\n"
				if n == "repquota" {
					out = "*** Report for project quotas on device /dev/x\n"
				}
				return []byte(out), nil, byID(n, args)
			}
		},
		"no row and enforcement not read as on": func(k *kernelSim) {
			k.fail = func(n string, args []string) ([]byte, error, bool) {
				if byID(n, args) {
					out := ""
					if n == "repquota" {
						out = "*** Report for project quotas on device /dev/x\n#0 -- 1 0 0 0 0 0\n\n\n"
					}
					return []byte(out), nil, true
				}
				return []byte("unrecognized\n"), nil, n == "xfs_quota" && len(args) > 3 && args[3] == "state -p"
			}
		},
		"ID cannot be read": func(k *kernelSim) {
			k.t.Cleanup(quota.SetProjectIDReaderForTesting(func(string) (uint32, error) { return 0, errors.New("inappropriate ioctl") }))
		},
	} {
		t.Run(name, func(t *testing.T) {
			forBothFS(t, func(t *testing.T, k *kernelSim) {
				lifted(k)
				written := len(k.writes)
				fail(k)
				err := k.attempt("n", false)
				if !errors.Is(err, errUnsafeShrink) || len(k.writes) != written {
					t.Fatalf("err = %v, written %q", err, k.writes[written:])
				}
			})
		})
	}
}

// The report that says which limits there were at start-up can fail at first:
// what counts is still what was there then.
func TestStartupReportReadLate(t *testing.T) {
	late := func(t *testing.T, k *kernelSim) {
		t.Helper()
		k.fail = func(n string, args []string) ([]byte, error, bool) {
			return nil, errors.New("exit status 1"), n == "repquota" || n == "xfs_quota"
		}
		k.a.primeAppliedQuotasFromDiskOnce()
		if k.a.ShrinkGuardPrimed() {
			t.Fatal("primed from a failed report")
		}
		k.fail = nil
	}
	t.Run("another directory since", func(t *testing.T) {
		forBothFS(t, func(t *testing.T, k *kernelSim) {
			k.mkdir("x")
			k.write("x", overNew)
			late(t, k)
			k.archive("x")
			k.mkdir("x")
			k.write("x", overNew)
			k.a.primeAppliedQuotasFromDiskOnce()
			k.pv("n", "x", newSize)
			if err := k.pass("n", false); err != nil || k.effective("x") != newSize {
				t.Fatalf("limit %d, err %v", k.effective("x"), err)
			}
		})
	})
	t.Run("ID without a limit, not read yet", func(t *testing.T) {
		forBothFS(t, func(t *testing.T, k *kernelSim) {
			k.nested("x", overNew)
			k.tags[k.dir("x")] = 4242
			late(t, k)
			k.pv("n", "x", newSize)
			if err := k.attempt("n", false); err != nil || k.effective("x") != newSize {
				t.Fatalf("limit %d, err %v", k.effective("x"), err)
			}
		})
	})
}

// A row whose usage cannot be read is not one that uses nothing.
func TestUnreadableUsageElsewhereRefuses(t *testing.T) {
	forBothFS(t, func(t *testing.T, k *kernelSim) {
		k.first(overNew)
		k.del("o", true)
		k.mkdir("y")
		k.pv("o", "y", newSize)
		k.fail = func(n string, args []string) ([]byte, error, bool) {
			switch {
			case n == "repquota" && slices.Contains(args, "-v"):
				return fmt.Appendf(nil, "#%d -- ? 0 400 0 0 0\n\n\n", k.oldID()), nil, true
			case n == "xfs_quota" && len(args) > 2 && strings.Contains(args[2], "-L "):
				return fmt.Appendf(nil, "#%d ? 0 400 00 [------]\n", k.oldID()), nil, true
			}
			return nil, nil, false
		}
		if err := k.attempt("o", false); err == nil || k.effective("x") != oldSize {
			t.Fatalf("limit of x = %d, err %v", k.effective("x"), err)
		}
	})
}

// A refusal is forgotten once a limit is in force.
func TestRefusalForgottenAfterApply(t *testing.T) {
	forBothFS(t, func(t *testing.T, k *kernelSim) {
		k.first(overNew)
		k.del("o", true)
		k.dropLines()
		k.pv("n", "x", newSize)
		if err := k.attempt("n", false); !errors.Is(err, errUnsafeShrink) || len(k.a.usageRefusals) != 1 {
			t.Fatalf("refusals %v, err %v", k.a.usageRefusals, err)
		}
		k.limits[k.oldID()] = 0
		if err := k.attempt("n", false); err != nil || len(k.a.usageRefusals) != 0 {
			t.Fatalf("refusals %v, err %v", k.a.usageRefusals, err)
		}
	})
}

// What an approving walk recorded is not data seen at start-up.
func TestMeasuredDataDoesNotHoldBackADirectoryWithoutALimit(t *testing.T) {
	forBothFS(t, func(t *testing.T, k *kernelSim) {
		k.mkdir("x")
		k.pv("n", "x", newSize)
		k.a.priorUsageFromDisk[k.dir("x")] = uint64(overNew << 10)
		k.a.priorUsageMeasuredAt[k.dir("x")] = time.Now()
		k.walkNeverEnds()
		if err := k.attempt("n", false); err != nil || k.effective("x") != newSize {
			t.Fatalf("limit %d, err %v", k.effective("x"), err)
		}
	})
}

// A recreated btrfs subvolume has no limit either; one with a limit keeps it.
func TestBtrfsSubvolumeWithoutALimit(t *testing.T) {
	for name, c := range map[string]struct {
		limit, listed, want string
	}{
		"none":       {"none", "x", "102400"},
		"in force":   {"409600", "x", "409600"},
		"not listed": {"none", "y", "none"},
		"unreadable": {"?", "x", "?"},
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			limit := c.limit
			withFakeRunner(t, &fakeRunner{fn: func(n string, args ...string) ([]byte, error) {
				if n == "btrfs" && len(args) > 2 && args[1] == "limit" {
					limit = args[2]
				}
				if n == "btrfs" && len(args) > 1 && args[0] == "qgroup" && args[1] == "show" {
					return fmt.Appendf(nil, "0/257 204800 204800 %s none %s\n", limit, c.listed), nil
				}
				return nil, nil
			}})
			pv, path := brownfieldPV(t, base, "x", 100<<10, 0)
			a := newTestAgentWithDirs(fake.NewSimpleClientset(pv), base, t.TempDir())
			a.fsType, a.quotaPath = quota.FSTypeBtrfs, base
			a.SetProcessAllNFS(true)
			a.appliedQuotas[path] = appliedQuota{enforcedBytes: 400 << 10, pvName: "gone"}
			// A walk that does not end: only a subvolume without a limit
			// does without one.
			a.usageWalk = func(context.Context, string) (uint64, error) { return 0, context.DeadlineExceeded }
			err := a.ensureQuota(context.Background(), pv, 0)
			if limit != c.want || (err == nil) != (c.want == "102400") {
				t.Fatalf("limit = %s, err %v", limit, err)
			}
		})
	}
}

// Data in a btrfs subvolume at start-up refuses only while a limit is in force
// (D54); without one the limit is set and the data above it reported.
func TestBtrfsSubvolumeSeenAtStart(t *testing.T) {
	for name, c := range map[string]struct {
		atStart, now string
		replaced     bool
		want         string
	}{
		"no limit":                   {"none", "none", false, "102400"},
		"no limit, another one":      {"none", "none", true, "102400"},
		"limit, another one":         {"409600", "none", true, "102400"},
		"limit, lifted":              {"409600", "none", false, "102400"},
		"limit, still in force":      {"409600", "409600", false, "409600"},
		"limit not readable, lifted": {"?", "none", true, "102400"},
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			limit := c.atStart
			withFakeRunner(t, &fakeRunner{fn: func(n string, args ...string) ([]byte, error) {
				if n == "btrfs" && len(args) > 2 && args[1] == "limit" {
					limit = args[2]
				}
				if n == "btrfs" && len(args) > 1 && args[0] == "qgroup" && args[1] == "show" {
					return fmt.Appendf(nil, "0/257 204800 204800 %s none x\n", limit), nil
				}
				return nil, nil
			}})
			pv, path := brownfieldPV(t, base, "x", 100<<10, 0)
			a := newTestAgentWithDirs(fake.NewSimpleClientset(pv), base, t.TempDir())
			a.fsType, a.quotaPath = quota.FSTypeBtrfs, base
			a.SetProcessAllNFS(true)
			recorder := events.NewFake(time.Hour)
			a.SetEventRecorder(recorder)
			a.primeAppliedQuotasFromDiskOnce()
			if c.replaced {
				recreate(t, path, 0)
			}
			old := pv.DeepCopy()
			old.Name = "gone"
			a.forgetAppliedQuotaForPV(old)
			limit = c.now
			err := a.ensureQuota(context.Background(), pv, 0)
			if limit != c.want || (err == nil) != (c.want == "102400") {
				t.Fatalf("limit = %s, err %v", limit, err)
			}
			if reported := recorder.Count(pv.Name, events.UsageAboveLimit); (reported == 1) != (err == nil) {
				t.Fatalf("UsageAboveLimit events = %d, err %v", reported, err)
			}
		})
	}
}
