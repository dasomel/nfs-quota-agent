/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package agent

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// fakeCall records one invocation made through fakeRunner.
type fakeCall struct {
	name string
	args []string
}

// fakeRunner is a scriptable quota.CommandRunner used to avoid invoking real
// system binaries from agent tests. fn decides the response for each call;
// calls records every invocation for assertions on command construction.
type fakeRunner struct {
	mu    sync.Mutex
	fn    func(name string, args ...string) ([]byte, error)
	calls []fakeCall
}

func (f *fakeRunner) Run(name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{name: name, args: args})
	fn := f.fn
	f.mu.Unlock()
	if fn == nil {
		return nil, nil
	}
	return fn(name, args...)
}

// callsSnapshot returns a stable copy for assertions while queue workers may
// still be invoking Run. Tests must not read f.calls directly outside f.mu.
func (f *fakeRunner) callsSnapshot() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

// withFakeRunner installs r as the quota package's CommandRunner for the
// duration of the test and restores the previous runner on cleanup.
func withFakeRunner(t testing.TB, r *fakeRunner) {
	t.Helper()
	restore := quota.SetCommandRunnerForTesting(r)
	t.Cleanup(restore)
}

// xfsQuotaState is a minimal in-memory stand-in for the kernel's XFS
// project quota table: it tracks each `limit -p bhard=...` call's project
// ID -> byte limit and answers a later `report -p -b` query from that
// state. Any fake xfs_quota runner that lets ensureQuota reach a successful
// apply needs this -- without it, the post-apply read-back verification
// (verifyQuotaOnDisk, #10) finds no matching project in the report and
// fails, since the report command must actually reflect what was applied
// rather than return a fixed string.
type xfsQuotaState struct {
	mu      sync.Mutex
	applied map[string]int64 // projectID string -> hard limit bytes
	// usedBytes overrides the report's "Used" column for every project this
	// state knows about -- 0 (the zero value) preserves the original
	// behavior. Tests exercising real usage (the shrink guard, #14) need
	// this: once a project has been through `limit -p`, the report always
	// has a matching entry, so GetDirUsages no longer falls back to a real
	// filepath.Walk of the test directory to determine usage -- the same
	// thing a real xfs_quota report's own Used column would supply in
	// production. All PVs/projects in one test share a single override
	// since no test here tracks more than one at a time.
	usedBytes int64
	// blockSize is the block size limits are held in, 0 for testBlockSize.
	blockSize int64
}

// testBlockSize is the XFS block size every agent test runs on (TestMain).
const testBlockSize = 4096

// TestMain keeps the block size from depending on the filesystem of the
// machine's temp directory.
func TestMain(m *testing.M) {
	quota.SetBlockSizeReaderForTesting(func(string) (int64, error) { return testBlockSize, nil })
	os.Exit(m.Run())
}

// setUsedBytes sets the value the report handler below reports as "Used"
// for every project it knows about.
func (s *xfsQuotaState) setUsedBytes(bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usedBytes = bytes
}

// handle answers a "-x -c <cmd> [path]" xfs_quota invocation if cmd is a
// `limit -p` or `report` call; ok is false for anything else (state/
// version checks), leaving the caller to answer those itself.
func (s *xfsQuotaState) handle(cmd string) (out []byte, ok bool) {
	switch {
	case strings.HasPrefix(cmd, "limit -p "):
		fields := strings.Fields(cmd)
		var projectID string
		var bhardBytes int64
		for _, f := range fields[2:] {
			if strings.HasPrefix(f, "bhard=") {
				if kb, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(f, "bhard="), "k"), 10, 64); err == nil {
					// The kernel holds whole blocks (XFS_B_TO_FSB).
					block := cmp.Or(s.blockSize, testBlockSize)
					bhardBytes = (kb*1024 + block - 1) / block * block
				}
			} else {
				projectID = f
			}
		}
		s.mu.Lock()
		if s.applied == nil {
			s.applied = map[string]int64{}
		}
		s.applied[projectID] = bhardBytes
		s.mu.Unlock()
		return []byte(""), true
	case strings.HasPrefix(cmd, "report"):
		s.mu.Lock()
		defer s.mu.Unlock()
		var targetID string
		fields := strings.Fields(cmd)
		for i := 0; i < len(fields)-1; i++ {
			if fields[i] == "-L" {
				targetID = fields[i+1]
				break
			}
		}
		var sb strings.Builder
		sb.WriteString("Project ID   Used   Soft   Hard   Warn/Grace\n")
		if targetID != "" {
			if bytes, ok := s.applied[targetID]; ok {
				fmt.Fprintf(&sb, "#%s     %d      0      %d    00 [------]\n", targetID, s.usedBytes/1024, bytes/1024)
			}
		} else {
			for id, bytes := range s.applied {
				fmt.Fprintf(&sb, "#%s     %d      0      %d    00 [------]\n", id, s.usedBytes/1024, bytes/1024)
			}
		}
		return []byte(sb.String()), true
	default:
		return nil, false
	}
}

// xfsStateOutput is `xfs_quota -x -f -c "state -p"` output as captured on a
// real kernel.
func xfsStateOutput(enforcement string) string {
	return "Project quota state on /data (/dev/loop0)\n  Accounting: ON\n  Enforcement: " + enforcement +
		"\n  Inode: #131 (2 blocks, 2 extents)\n"
}

// xfsHappyRunner returns a fakeRunner that answers every findmnt/xfs_quota
// call needed for a successful xfs detect+check+apply+verify flow.
func xfsHappyRunner() *fakeRunner {
	state := &xfsQuotaState{}
	return &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		switch name {
		case "findmnt":
			return []byte("xfs\n"), nil
		case "xfs_quota":
			if len(args) > 0 && args[0] == "-V" {
				return []byte("xfs_quota version 1.0"), nil
			}
			if len(args) >= 3 && args[1] == "-c" {
				if out, ok := state.handle(args[2]); ok {
					return out, nil
				}
			}
			return []byte(xfsStateOutput("ON")), nil
		default:
			return []byte(""), nil
		}
	}}
}

// xfsHappyRunnerWithState is xfsHappyRunner but also returns the
// xfsQuotaState backing it, for tests that need to reach into that state
// directly -- e.g. via setUsedBytes, to simulate real on-disk usage the
// report should reflect (the shrink guard, #14).
func xfsHappyRunnerWithState() (*fakeRunner, *xfsQuotaState) {
	state := &xfsQuotaState{}
	runner := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		switch name {
		case "findmnt":
			return []byte("xfs\n"), nil
		case "xfs_quota":
			if len(args) > 0 && args[0] == "-V" {
				return []byte("xfs_quota version 1.0"), nil
			}
			if len(args) >= 3 && args[1] == "-c" {
				if out, ok := state.handle(args[2]); ok {
					return out, nil
				}
			}
			return []byte(xfsStateOutput("ON")), nil
		default:
			return []byte(""), nil
		}
	}}
	return runner, state
}

// ext4QuotaState is xfsQuotaState's ext4 counterpart: a minimal in-memory
// stand-in for the kernel's ext4 project quota table, tracking each
// `setquota -P` call's project ID -> byte hard limit and answering a later
// `repquota -P` query from that state. Needed for the same reason
// xfsQuotaState is: the post-apply read-back verification (verifyQuotaOnDisk,
// #10) requires the report to actually reflect what setquota just "applied,"
// not a fixed canned string.
type ext4QuotaState struct {
	mu      sync.Mutex
	applied map[string]int64 // projectID string -> hard limit bytes
}

// handleSetquota records the hard limit `setquota -P <id> <soft> <hard> <isoft> <ihard> <path>`
// sets for id -- see ApplyExt4Quota's call in internal/quota/ext4.go for the
// exact argument order this mirrors.
func (s *ext4QuotaState) handleSetquota(args []string) ([]byte, error) {
	// args: ["-P", projectID, blockSoft, blockHard, inodeSoft, inodeHard, quotaPath]
	if len(args) < 4 {
		return nil, fmt.Errorf("unexpected setquota args: %v", args)
	}
	projectID := args[1]
	hardKB, err := strconv.ParseInt(args[3], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("unexpected setquota hard limit %q: %w", args[3], err)
	}
	s.mu.Lock()
	if s.applied == nil {
		s.applied = map[string]int64{}
	}
	s.applied[projectID] = hardKB * 1024
	s.mu.Unlock()
	return []byte(""), nil
}

// handleRepquota renders `repquota -P`'s stdout format well enough for
// parseExt4RepquotaOutput (internal/quota/report.go) to resolve each known
// project ID's hard limit: "#<id> -- <used> <soft> <hard> <inodeUsed> <inodeHard>".
func (s *ext4QuotaState) handleRepquota() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sb strings.Builder
	sb.WriteString("Project ID      used    soft    hard  grace    used  soft  hard  grace\n")
	sb.WriteString("----------------------------------------------------------------------\n")
	for id, bytes := range s.applied {
		fmt.Fprintf(&sb, "#%s      --       0       0    %d       0     0     0\n", id, bytes/1024)
	}
	sb.WriteString("\n\n") // a finished report
	return []byte(sb.String())
}

// ext4HappyRunner returns a fakeRunner that answers every chattr/setquota/
// repquota call needed for a successful ext4 apply+verify flow -- the ext4
// analog of xfsHappyRunner.
func ext4HappyRunner() *fakeRunner {
	state := &ext4QuotaState{}
	return &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		switch name {
		case "xfs_quota":
			return []byte(xfsStateOutput("ON")), nil
		case "chattr":
			return []byte(""), nil
		case "setquota":
			return state.handleSetquota(args)
		case "repquota":
			return state.handleRepquota(), nil
		case "findmnt":
			return []byte("ext4\n"), nil
		default:
			return []byte(""), nil
		}
	}}
}

// newTestAgent builds a QuotaAgent wired to a fake clientset and temp-file
// backed projects/projid files, ready for direct manipulation by tests
// (package-internal test, so unexported fields are reachable).
func newTestAgent(t testing.TB, client *fake.Clientset) *QuotaAgent {
	t.Helper()
	return newTestAgentWithDirs(client, t.TempDir(), t.TempDir())
}

// newTestAgentWithDirs is newTestAgent with caller-managed base and state
// directories, used by benchmark iterations that must tear down temp dirs at
// the end of each iteration instead of accumulating t.TempDir() cleanups
// across b.N.
func newTestAgentWithDirs(client *fake.Clientset, base, stateDir string) *QuotaAgent {
	a := NewQuotaAgent(client, base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	// Constructor defaults stateDir to the real host path
	// /var/lib/nfs-quota-agent; point it at a temp dir instead so tests
	// never touch that path.
	a.SetStateDir(stateDir)
	tagAsMapped(a)
	return a
}

// tagAsMapped stands in for the kernel: a directory carries the project ID a's
// projects file gives it, 0 without a line. The reader stays installed until
// the next agent or stub replaces it.
func tagAsMapped(a *QuotaAgent) {
	quota.SetProjectIDReaderForTesting(func(path string) (uint32, error) {
		projects, err := quota.ReadProjectsFile(a.projectsFile)
		if err != nil {
			return 0, err
		}
		for id, mapped := range projects {
			if mapped == path {
				tag, err := strconv.ParseUint(id, 10, 32)
				return uint32(tag), err
			}
		}
		return 0, nil
	})
}

// seenAtStart is the start-up snapshot of a directory holding used bytes under
// no limit.
func seenAtStart(t *testing.T, a *QuotaAgent, path string, used uint64) {
	t.Helper()
	dir, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	a.priorUsageFromDisk[path] = used
	a.unlimitedAtStart = map[string]os.FileInfo{path: dir}
}

// keptTags stands in for the kernel where a test is about a limit in force: a
// directory keeps the project ID an apply gave it when its mapping line goes.
func keptTags(t *testing.T, a *QuotaAgent, runner *fakeRunner) {
	t.Helper()
	tags := tagsOf(t, a)
	inner := runner.fn
	runner.fn = func(name string, args ...string) ([]byte, error) {
		out, err := inner(name, args...)
		path, id := "", ""
		if name == "chattr" { // -R +P -p <id> <path>
			id, path = args[len(args)-2], args[len(args)-1]
		} else if name == "xfs_quota" && len(args) > 2 && strings.HasPrefix(args[2], "project -s ") {
			fields := strings.Fields(args[2]) // project -s -p <path> <id>
			id, path = fields[len(fields)-1], fields[len(fields)-2]
		}
		if n, parseErr := strconv.ParseUint(id, 10, 32); err == nil && parseErr == nil {
			tags[path] = uint32(n)
		}
		return out, err
	}
	t.Cleanup(quota.SetProjectIDReaderForTesting(func(path string) (uint32, error) { return tags[path], nil }))
}

// writeEmptyProjectMappings gives tests that deliberately prime an otherwise
// empty filesystem the same readable mapping files a configured agent has on
// a real host. A missing mapping is a strict-report failure, not proof that
// no project quotas exist.
func writeEmptyProjectMappings(t *testing.T, a *QuotaAgent) {
	t.Helper()
	for _, path := range []string{a.projectsFile, a.projidFile} {
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatalf("write empty project mapping %s: %v", path, err)
		}
	}
}

func newBoundPV(name, nfsPath string, capacityGi int64) *v1.PersistentVolume {
	return &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PersistentVolumeSpec{
			Capacity: v1.ResourceList{
				v1.ResourceStorage: *resource.NewQuantity(capacityGi*1024*1024*1024, resource.BinarySI),
			},
			PersistentVolumeSource: v1.PersistentVolumeSource{
				NFS: &v1.NFSVolumeSource{Server: "nfs.example.com", Path: nfsPath},
			},
			ClaimRef: &v1.ObjectReference{Namespace: "default", Name: name + "-claim"},
		},
		Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
	}
}

// countReportCalls counts how many of calls are an xfs_quota report
// invocation ("xfs_quota -x -c 'report ...'"), as opposed to a project/limit
// mutation or a detect/version probe -- used by #92's tests to isolate the
// shrink/brownfield guard's usage-report fetches from the rest of a normal
// apply flow's runner traffic.
func countReportCalls(calls []fakeCall) int {
	n := 0
	for _, c := range calls {
		// Whole reports: a read of one project by ID is not the usage read.
		if c.name == "xfs_quota" && len(c.args) >= 3 && c.args[1] == "-c" && strings.HasPrefix(c.args[2], "report") && !strings.Contains(c.args[2], "-L ") {
			n++
		}
	}
	return n
}

// waitFor polls cond until it returns true or timeout elapses, failing the
// test if the timeout is reached. Poll interval is capped well under 100ms
// per the no-flaky-sleep constraint.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %s", timeout)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitForProgress polls progress until done(progress()) is true. Unlike
// waitFor's fixed total deadline, it fails only when the observed progress
// value has not changed for a full stall window, so a slow-but-advancing
// workload (e.g. fsync-bound on a loaded host) is not misreported as hung;
// cap is an absolute backstop against a workload that crawls forever.
func waitForProgress[S comparable](t testing.TB, stall, cap time.Duration, progress func() S, done func(S) bool) {
	t.Helper()
	start := time.Now()
	last := progress()
	if done(last) {
		return
	}
	lastChange := start
	for {
		time.Sleep(time.Millisecond)
		cur := progress()
		if done(cur) {
			return
		}
		now := time.Now()
		if cur != last {
			last, lastChange = cur, now
		}
		if now.Sub(lastChange) > stall {
			t.Fatalf("no progress for %s (stuck at %+v)", stall, cur)
		}
		if now.Sub(start) > cap {
			t.Fatalf("not done within absolute cap %s (progress %+v)", cap, cur)
		}
	}
}
