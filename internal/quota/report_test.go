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

package quota

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadColonMapping(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    map[string]string
	}{
		{
			name:    "blank and comment lines skipped",
			content: "\n   \n#comment\n100:/data/pvc-1\n",
			want:    map[string]string{"100": "/data/pvc-1"},
		},
		{
			name:    "line without colon ignored",
			content: "no-colon-here\n100:/data/pvc-1\n",
			want:    map[string]string{"100": "/data/pvc-1"},
		},
		{
			name:    "value keeps everything after the first colon",
			content: "42:/path/with:colon\n",
			want:    map[string]string{"42": "/path/with:colon"},
		},
		{
			name:    "duplicate key last wins",
			content: "100:/first\n100:/second\n",
			want:    map[string]string{"100": "/second"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mapping")
			if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			got, err := readColonMapping(path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("readColonMapping(%q) = %v, want %v", tc.content, got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("readColonMapping(%q)[%q] = %q, want %q", tc.content, k, got[k], v)
				}
			}
		})
	}

	t.Run("missing file returns empty non-nil map and an error", func(t *testing.T) {
		got, err := readColonMapping(filepath.Join(t.TempDir(), "does-not-exist"))
		if err == nil {
			t.Fatal("expected error for missing file")
		}
		if got == nil {
			t.Fatal("expected non-nil map for missing file")
		}
		if len(got) != 0 {
			t.Errorf("expected empty map, got %v", got)
		}
	})
}

func TestGetXFSQuotaReport_InvalidArgument(t *testing.T) {
	r := &fakeRunner{}
	withFakeRunner(t, r)

	_, _, err := GetXFSQuotaReport("/data/proj ect", "/etc/projects", "/etc/projid")
	if err == nil {
		t.Fatal("expected error")
	}
	if len(r.calls) != 0 {
		t.Errorf("expected zero calls, got %d", len(r.calls))
	}
}

func TestGetExt4QuotaReport_InvalidArgument(t *testing.T) {
	r := &fakeRunner{}
	withFakeRunner(t, r)

	_, _, err := GetExt4QuotaReport("/data/proj ect", "/etc/projects", "/etc/projid")
	if err == nil {
		t.Fatal("expected error")
	}
	if len(r.calls) != 0 {
		t.Errorf("expected zero calls, got %d", len(r.calls))
	}
}

func TestGetXFSQuotaReport_CommandError(t *testing.T) {
	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		return []byte("some output"), errors.New("boom")
	}}
	withFakeRunner(t, r)

	_, _, err := GetXFSQuotaReport("/data", "/etc/projects", "/etc/projid")
	if err == nil {
		t.Fatal("expected error")
	}
	if len(r.calls) != 1 || r.calls[0].name != "xfs_quota" {
		t.Errorf("expected single xfs_quota call, got %+v", r.calls)
	}
}

func TestGetXFSQuotaReport_NoMatchingProjects(t *testing.T) {
	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		return []byte("Project ID   Used   Soft   Hard   Warn/Grace\n#proj1     100    0      200    00 [------]\n"), nil
	}}
	withFakeRunner(t, r)

	// Nonexistent projectsFile/projidFile: os.ReadFile fails, both maps
	// stay pre-populated-empty rather than panicking.
	quotaMap, usageMap, err := GetXFSQuotaReport("/data", "/does/not/exist/projects", "/does/not/exist/projid")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(quotaMap) != 0 || len(usageMap) != 0 {
		t.Errorf("expected empty maps when no project mapping found, got quota=%v usage=%v", quotaMap, usageMap)
	}
}

func TestStrictQuotaReports_MappingFileReadError(t *testing.T) {
	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		return []byte("Project ID   Used   Soft   Hard   Warn/Grace\n"), nil
	}}
	withFakeRunner(t, r)

	dir := t.TempDir()
	projectsFile := filepath.Join(dir, "projects")
	projidFile := filepath.Join(dir, "projid")
	if err := os.WriteFile(projectsFile, nil, 0o644); err != nil {
		t.Fatalf("write projects: %v", err)
	}
	if err := os.WriteFile(projidFile, nil, 0o644); err != nil {
		t.Fatalf("write projid: %v", err)
	}

	// wantErr pins which file the error names, not just that one occurred:
	// both reports read their two mapping files through adjacent, identical
	// readColonMapping calls, so a path paired with the other file's message
	// would otherwise go unnoticed.
	strictCases := []struct {
		name             string
		report           func(basePath, projectsFile, projidFile string) (map[string]uint64, map[string]uint64, error)
		projects, projid string
		wantErr          string
	}{
		{"xfs unreadable projid", GetXFSQuotaReportStrict, projectsFile, dir, "read projid file"},
		{"xfs unreadable projects", GetXFSQuotaReportStrict, dir, projidFile, "read projects file"},
		{"ext4 unreadable projects", GetExt4QuotaReportStrict, dir, projidFile, "read projects file"},
		{"ext4 unreadable projid", GetExt4QuotaReportStrict, projectsFile, dir, "read projid file"},
	}
	for _, tc := range strictCases {
		_, _, err := tc.report("/data", tc.projects, tc.projid)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: err = %v, want an error naming %q", tc.name, err, tc.wantErr)
		}
	}

	// The established best-effort API intentionally remains tolerant for
	// reporting callers that can still provide a useful directory walk.
	if _, _, err := GetXFSQuotaReport("/data", projectsFile, dir); err != nil {
		t.Fatalf("non-strict XFS report unexpectedly failed: %v", err)
	}
	if _, _, err := GetExt4QuotaReport("/data", dir, projidFile); err != nil {
		t.Fatalf("non-strict ext4 report unexpectedly failed: %v", err)
	}
	if _, _, err := GetExt4QuotaReport("/data", projectsFile, dir); err != nil {
		t.Fatalf("non-strict ext4 report unexpectedly failed: %v", err)
	}
}

func TestGetXFSQuotaReport_ResolvesPathFromConfiguredFiles(t *testing.T) {
	dir := t.TempDir()
	projectsFile := filepath.Join(dir, "projects")
	projidFile := filepath.Join(dir, "projid")
	if err := os.WriteFile(projectsFile, []byte("100:/data/pvc-1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile projects: %v", err)
	}
	if err := os.WriteFile(projidFile, []byte("pvc-1:100\n"), 0o644); err != nil {
		t.Fatalf("WriteFile projid: %v", err)
	}

	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		return []byte("Project ID   Used   Soft   Hard   Warn/Grace\n#pvc-1     100    0      2097152    00 [------]\n"), nil
	}}
	withFakeRunner(t, r)

	quotaMap, usageMap, err := GetXFSQuotaReport("/data", projectsFile, projidFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if usageMap["/data/pvc-1"] != 100*1024 {
		t.Errorf("usageMap[/data/pvc-1] = %d, want %d", usageMap["/data/pvc-1"], 100*1024)
	}
	if quotaMap["/data/pvc-1"] != 2097152*1024 {
		t.Errorf("quotaMap[/data/pvc-1] = %d, want %d", quotaMap["/data/pvc-1"], 2097152*1024)
	}

	// A second projectsFile/projidFile pair pointing at different content
	// must resolve independently -- this is the behavior the previous
	// hardcoded /etc/projects and /etc/projid could never demonstrate.
	dir2 := t.TempDir()
	projectsFile2 := filepath.Join(dir2, "projects")
	projidFile2 := filepath.Join(dir2, "projid")
	if err := os.WriteFile(projectsFile2, []byte("100:/other/pvc-1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile projects2: %v", err)
	}
	if err := os.WriteFile(projidFile2, []byte("pvc-1:100\n"), 0o644); err != nil {
		t.Fatalf("WriteFile projid2: %v", err)
	}

	quotaMap2, _, err := GetXFSQuotaReport("/data", projectsFile2, projidFile2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := quotaMap2["/data/pvc-1"]; ok {
		t.Errorf("quotaMap2 resolved /data/pvc-1 using the first pair's file content — projectsFile/projidFile parameters are not actually isolating reads")
	}
	if quotaMap2["/other/pvc-1"] != 2097152*1024 {
		t.Errorf("quotaMap2[/other/pvc-1] = %d, want %d", quotaMap2["/other/pvc-1"], 2097152*1024)
	}
}

func TestGetExt4QuotaReport_CommandError(t *testing.T) {
	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		return []byte("some output"), errors.New("boom")
	}}
	withFakeRunner(t, r)

	_, _, err := GetExt4QuotaReport("/data", "/etc/projects", "/etc/projid")
	if err == nil {
		t.Fatal("expected error")
	}
	if len(r.calls) != 1 || r.calls[0].name != "repquota" {
		t.Errorf("expected single repquota call, got %+v", r.calls)
	}
}

func TestGetExt4QuotaReport_NoMatchingProjects(t *testing.T) {
	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		return []byte("Project        used    soft    hard  grace   used  soft  hard  grace\n#100      --   100      0    200                5     0     0\n"), nil
	}}
	withFakeRunner(t, r)

	quotaMap, usageMap, err := GetExt4QuotaReport("/data", "/does/not/exist/projects", "/does/not/exist/projid")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(quotaMap) != 0 || len(usageMap) != 0 {
		t.Errorf("expected empty maps when no project mapping found, got quota=%v usage=%v", quotaMap, usageMap)
	}
}

func TestGetExt4QuotaReport_ResolvesPathFromConfiguredFile(t *testing.T) {
	dir := t.TempDir()
	projectsFile := filepath.Join(dir, "projects")
	if err := os.WriteFile(projectsFile, []byte("100:/data/pvc-1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile projects: %v", err)
	}

	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		return []byte("Project        used    soft    hard  grace   used  soft  hard  grace\n#100      --   100      0    2097152                5     0     0\n"), nil
	}}
	withFakeRunner(t, r)

	// No projid file, so this exercises the "#<id>" resolution path only.
	quotaMap, usageMap, err := GetExt4QuotaReport("/data", projectsFile, "/does/not/exist/projid")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if usageMap["/data/pvc-1"] != 100*1024 {
		t.Errorf("usageMap[/data/pvc-1] = %d, want %d", usageMap["/data/pvc-1"], 100*1024)
	}
	if quotaMap["/data/pvc-1"] != 2097152*1024 {
		t.Errorf("quotaMap[/data/pvc-1] = %d, want %d", quotaMap["/data/pvc-1"], 2097152*1024)
	}
}

// TestGetExt4QuotaReport_ResolvesNameKeyedRow reproduces the real-kernel
// finding behind PR #155's ext4 Air-Gap E2E failure: `repquota -P` does
// not print "#<id>" for a project that has an /etc/projid name -- it
// prints the name -- and AddProject always registers one. This fixture is
// not hand-written: it is the literal stdout of `repquota -P` run against
// a real `mkfs.ext4 -O project,quota` / `mount -o prjquota` filesystem on
// a real kernel (colima VM, aarch64 Ubuntu 24.04), after applying a
// project quota named "pv-e2e" the same way ApplyExt4Quota does (chattr -R
// +P -p <id>, then setquota -P <id> 0 <kb> 0 0). Before PR #155's fix,
// parseExt4RepquotaOutput only recognized "#<id>" rows and silently
// dropped this one, which is exactly what made ensureQuota's read-back
// verification (agent.go's verifyQuotaOnDisk) fail unconditionally for
// every ext4 PV in CI.
func TestGetExt4QuotaReport_ResolvesNameKeyedRow(t *testing.T) {
	dir := t.TempDir()
	projectsFile := filepath.Join(dir, "projects")
	projidFile := filepath.Join(dir, "projid")
	if err := os.WriteFile(projectsFile, []byte("12345:/mnt/ext4test/pvc-e2e\n"), 0o644); err != nil {
		t.Fatalf("WriteFile projects: %v", err)
	}
	if err := os.WriteFile(projidFile, []byte("pv-e2e:12345\n"), 0o644); err != nil {
		t.Fatalf("WriteFile projid: %v", err)
	}

	const realRepquotaOutput = "*** Report for project quotas on device /dev/loop3\n" +
		"Block grace time: 7days; Inode grace time: 7days\n" +
		"                        Block limits                File limits\n" +
		"Project         used    soft    hard  grace    used  soft  hard  grace\n" +
		"----------------------------------------------------------------------\n" +
		"pv-e2e    --       4       0  102400              1     0     0       \n" +
		"#0        --      20       0       0              2     0     0       \n"

	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		return []byte(realRepquotaOutput), nil
	}}
	withFakeRunner(t, r)

	quotaMap, usageMap, err := GetExt4QuotaReport("/mnt/ext4test", projectsFile, projidFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	const path = "/mnt/ext4test/pvc-e2e"
	if usageMap[path] != 4*1024 {
		t.Errorf("usageMap[%s] = %d, want %d", path, usageMap[path], 4*1024)
	}
	if quotaMap[path] != 102400*1024 {
		t.Errorf("quotaMap[%s] = %d, want %d", path, quotaMap[path], 102400*1024)
	}
	// #0 has no projects-file entry and must not resolve to anything.
	if len(quotaMap) != 1 || len(usageMap) != 1 {
		t.Errorf("expected exactly one resolved path, got quota=%v usage=%v", quotaMap, usageMap)
	}
}

// Expected values come from measurements on XFS with 4 KiB blocks (#374:
// 2000000 is held as 2002944, 1200000 as 1200128) and from the kernel rule:
// the KiB sent, rounded up to whole filesystem blocks (XFS_B_TO_FSB).
func TestExpectedEnforcedBytes(t *testing.T) {
	// want for XFS blocks of 1K, 4K and 64K; ext4 ignores the block size.
	sizes := []struct {
		name                 string
		sizeBytes            int64
		ext4                 int64
		xfs1k, xfs4k, xfs64k int64
	}{
		{"1G", 1000000000, 999999488, 999999488, 1000001536, 1000013824},
		{"10G", 10000000000, 10000000000, 10000000000, 10000003072, 10000007168},
		{"2M", 2000000, 1999872, 1999872, 2002944, 2031616},
		{"3M", 3000000, 2999296, 2999296, 3002368, 3014656},
		{"1.2M", 1200000, 1199104, 1199104, 1200128, 1245184},
		{"below 1 KiB", 500, 1024, 1024, 4096, 65536},
		{"1Gi", 1073741824, 1073741824, 1073741824, 1073741824, 1073741824},
	}
	for _, tc := range sizes {
		t.Run(tc.name, func(t *testing.T) {
			check := func(fsType string, blockSize, want int64) {
				if got := ExpectedEnforcedBytes(fsType, tc.sizeBytes, blockSize); got != want {
					t.Errorf("ExpectedEnforcedBytes(%q, %d, %d) = %d, want %d", fsType, tc.sizeBytes, blockSize, got, want)
				}
			}
			// 512-byte blocks never change a whole KiB.
			check(FSTypeXFS, 512, tc.ext4)
			check(FSTypeXFS, 1024, tc.xfs1k)
			check(FSTypeXFS, 4096, tc.xfs4k)
			check(FSTypeXFS, 65536, tc.xfs64k)
			check(FSTypeExt4, 65536, tc.ext4)
			check(FSTypeExt4, 0, tc.ext4)
			check(FSTypeBtrfs, 65536, tc.sizeBytes)
			check("zfs", 0, tc.sizeBytes)
		})
	}
}

// Rounding up must not wrap: a size whose limit does not fit an int64 expects
// the largest one, which no report of it matches.
func TestExpectedEnforcedBytesNearMaxInt64(t *testing.T) {
	const lastBlock = math.MaxInt64 - 65535 // the largest 64 KiB multiple
	for _, tc := range []struct{ size, blockSize, want int64 }{
		{math.MaxInt64, 4096, math.MaxInt64},
		{lastBlock + 1024, 65536, math.MaxInt64},
		{lastBlock, 65536, lastBlock},
		{math.MaxInt64, 1024, math.MaxInt64 - 1023},
	} {
		if got := ExpectedEnforcedBytes(FSTypeXFS, tc.size, tc.blockSize); got != tc.want {
			t.Errorf("ExpectedEnforcedBytes(XFS, %d, %d) = %d, want %d", tc.size, tc.blockSize, got, tc.want)
		}
	}
}

func TestBlockSize(t *testing.T) {
	// The real statfs, on whatever holds the temp directory.
	if size, err := BlockSize(t.TempDir()); err != nil || size < 512 || size&(size-1) != 0 {
		t.Errorf("BlockSize(temp dir) = %d, %v, want a power of two of at least 512", size, err)
	}
	if _, err := BlockSize(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("BlockSize of a missing path succeeded")
	}
	for _, reported := range []int64{0, -1} {
		restore := SetBlockSizeReaderForTesting(func(string) (int64, error) { return reported, nil })
		if size, err := BlockSize("/data"); err == nil {
			t.Errorf("BlockSize with statfs reporting %d = %d, want an error", reported, size)
		}
		restore()
	}
	// A failed statfs is an error whatever size comes with it.
	failed := errors.New("input/output error")
	t.Cleanup(SetBlockSizeReaderForTesting(func(string) (int64, error) { return 4096, failed }))
	if size, err := BlockSize("/data"); !errors.Is(err, failed) {
		t.Errorf("BlockSize with a failing statfs = %d, %v, want its error", size, err)
	}
}

// FuzzParseXFSQuotaReportOutput fuzzes the pure-parsing half of
// GetXFSQuotaReport against arbitrary `xfs_quota -x -c "report -p -b"`
// stdout -- see #7: the same treatment PR #65 already gave
// parseBtrfsQgroupShow, extended to the two report parsers that issue's
// earlier comment named as still uncovered. Unlike the btrfs parser, a
// path here never comes from the report line itself -- only from the
// caller-supplied nameToPaths/projectPaths maps -- so there's no
// path-traversal-from-output risk to check; the contract fuzzed here is
// simply "never panic, and never emit a path this input couldn't
// legitimately resolve to."
func FuzzParseXFSQuotaReportOutput(f *testing.F) {
	seeds := []string{
		"",
		"Project ID   Used   Soft   Hard   Warn/Grace\n#pvc-1     100    0      2097152    00 [------]\n",
		"#100     100    0      2097152    00 [------]\n",
		"#pvc-1 not-a-number not-a-number not-a-number\n",
		"#pvc-1 -1 -1 -1\n",
		"#pvc-1 18446744073709551615 18446744073709551615 18446744073709551615\n",
		"garbage\nmore garbage\n",
		"#unknown-project 100 0 2097152\n",
		"#pvc-1 100 0\n",
		"\x00\x01\x02 1 1 1\n",
		"#pvc-1 100 0 2097152 extra fields here\n",
		"#프로젝트 100 0 2097152\n",
	}
	for _, seed := range seeds {
		f.Add(seed)
	}

	nameToPaths := map[string]string{"pvc-1": "/data/pvc-1"}
	projectPaths := map[string]string{"100": "/data/pvc-1"}
	validPaths := map[string]bool{"/data/pvc-1": true}

	f.Fuzz(func(t *testing.T, output string) {
		quotaMap, usageMap := parseXFSQuotaReportOutput([]byte(output), nameToPaths, projectPaths)
		for path := range usageMap {
			if !validPaths[path] {
				t.Fatalf("usageMap contains an unexpected path %q for input %q", path, output)
			}
		}
		for path := range quotaMap {
			if !validPaths[path] {
				t.Fatalf("quotaMap contains an unexpected path %q for input %q", path, output)
			}
		}
	})
}

// FuzzParseExt4RepquotaOutput is FuzzParseXFSQuotaReportOutput's ext4
// counterpart, fuzzing parseExt4RepquotaOutput against arbitrary
// `repquota -P` stdout.
func FuzzParseExt4RepquotaOutput(f *testing.F) {
	seeds := []string{
		"",
		"Project        used    soft    hard  grace   used  soft  hard  grace\n#100      --   100      0    2097152                5     0     0\n",
		"#100-- 100 0 2097152\n",
		"#100++ 100 0 2097152\n",
		"#not-a-number -- 100 0 2097152\n",
		"#100 -1 -1 -1 -1\n",
		"#100 18446744073709551615 18446744073709551615 18446744073709551615 18446744073709551615\n",
		"garbage\nmore garbage\n",
		"#999 -- 100 0 2097152\n",
		"#100 -- 100 0\n",
		"\x00\x01\x02 1 1 1 1\n",
		"#100 -- 100 0 2097152 extra columns here\n",
		// Real repquota -P names the row instead of "#<id>" whenever the
		// project has an /etc/projid entry -- see
		// TestGetExt4QuotaReport_ResolvesNameKeyedRow.
		"pv-e2e    --       4       0  102400              1     0     0\n",
		"unknown-name -- 100 0 2097152\n",
	}
	for _, seed := range seeds {
		f.Add(seed)
	}

	projectPaths := map[string]string{"100": "/data/pvc-1"}
	nameToPaths := map[string]string{"pv-e2e": "/data/pvc-1"}
	validPaths := map[string]bool{"/data/pvc-1": true}

	f.Fuzz(func(t *testing.T, output string) {
		quotaMap, usageMap := parseExt4RepquotaOutput([]byte(output), projectPaths, nameToPaths)
		for path := range usageMap {
			if !validPaths[path] {
				t.Fatalf("usageMap contains an unexpected path %q for input %q", path, output)
			}
		}
		for path := range quotaMap {
			if !validPaths[path] {
				t.Fatalf("quotaMap contains an unexpected path %q for input %q", path, output)
			}
		}
	})
}

func TestGetXFSProjectHardLimit_ArgvShape(t *testing.T) {
	// validateQuotaArg rejection cases
	invalidPaths := []string{
		"",
		"   ",
		"/data/path with spaces",
		"/data/'quote'",
		"/data/\"doublequote\"",
		"/data/\x00control",
	}
	for _, badPath := range invalidPaths {
		r := &fakeRunner{}
		withFakeRunner(t, r)
		_, _, err := GetXFSProjectHardLimit(badPath, 100)
		if err == nil {
			t.Errorf("expected validateQuotaArg error for basePath %q, got nil", badPath)
		}
		if len(r.calls) != 0 {
			t.Errorf("expected 0 runner calls for invalid path %q, got %d", badPath, len(r.calls))
		}
	}

	// Successful argv shape verification
	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		out := "Project ID   Used   Soft   Hard   Warn/Grace\n#42          0      0    102400   00 [------]\n"
		return []byte(out), nil
	}}
	withFakeRunner(t, r)

	hardBytes, found, err := GetXFSProjectHardLimit("/exports/pvc-1", 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected found=true")
	}
	if hardBytes != 102400*1024 {
		t.Fatalf("expected hardBytes %d, got %d", 102400*1024, hardBytes)
	}

	if len(r.calls) != 1 {
		t.Fatalf("expected 1 runner call, got %d", len(r.calls))
	}
	call := r.calls[0]
	if call.name != "xfs_quota" {
		t.Errorf("expected command xfs_quota, got %q", call.name)
	}
	wantArgs := []string{"-x", "-c", "report -p -b -n -L 42 -U 42", "/exports/pvc-1"}
	if len(call.args) != len(wantArgs) {
		t.Fatalf("expected %d args, got %d: %+v", len(wantArgs), len(call.args), call.args)
	}
	for i := range wantArgs {
		if call.args[i] != wantArgs[i] {
			t.Errorf("arg[%d]: expected %q, got %q", i, wantArgs[i], call.args[i])
		}
	}
}

func TestGetXFSProjectReport_Used(t *testing.T) {
	for out, want := range map[string]uint64{
		"#42          500    0      2048   00 [------]\n": 500 * 1024,
		"#42          bad    0      2048   00 [------]\n": 0,
		"#43          500    0      2048   00 [------]\n": 0,
	} {
		withFakeRunner(t, &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte(out), nil }})
		_, used, _, err := GetXFSProjectReport("/exports/pvc-1", 42)
		if err != nil || used != want {
			t.Errorf("%q: used = %d, err = %v, want %d", out, used, err, want)
		}
	}
}

func TestGetXFSProjectHardLimit_CommandError(t *testing.T) {
	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		return nil, errors.New("simulated xfs_quota execution failure")
	}}
	withFakeRunner(t, r)

	_, _, err := GetXFSProjectHardLimit("/exports/pvc-1", 100)
	if err == nil {
		t.Fatal("expected error on command failure, got nil")
	}
	if !strings.Contains(err.Error(), "simulated xfs_quota execution failure") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestParseXFSProjectHardLimitOutput(t *testing.T) {
	t.Run("found with KB limit", func(t *testing.T) {
		output := "Project ID   Used   Soft   Hard   Warn/Grace\n#42          500    0      2048   00 [------]\n"
		limit, found, err := parseXFSProjectHardLimitOutput([]byte(output), 42)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !found {
			t.Fatal("expected found=true")
		}
		if limit != 2048*1024 {
			t.Fatalf("expected %d bytes, got %d", 2048*1024, limit)
		}
	})

	t.Run("found with unit suffix", func(t *testing.T) {
		output := "Project ID   Used   Soft   Hard   Warn/Grace\n--------------------------------------------\n#100         10M    0      100M   00 [------]\n"
		limit, found, err := parseXFSProjectHardLimitOutput([]byte(output), 100)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !found {
			t.Fatal("expected found=true")
		}
		// 100M in KB is 100 * 1024 KB = 102400 KB, in bytes = 104857600 bytes
		if limit != 100*1024*1024 {
			t.Fatalf("expected %d bytes, got %d", 100*1024*1024, limit)
		}
	})

	t.Run("not found - empty report", func(t *testing.T) {
		output := "Project ID   Used   Soft   Hard   Warn/Grace\n--------------------------------------------\n"
		limit, found, err := parseXFSProjectHardLimitOutput([]byte(output), 42)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if found || limit != 0 {
			t.Fatalf("expected (0, false), got (%d, %v)", limit, found)
		}
	})

	t.Run("not found - other project present", func(t *testing.T) {
		output := "Project ID   Used   Soft   Hard   Warn/Grace\n#99          500    0      2048   00 [------]\n"
		limit, found, err := parseXFSProjectHardLimitOutput([]byte(output), 42)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if found || limit != 0 {
			t.Fatalf("expected (0, false), got (%d, %v)", limit, found)
		}
	})

	t.Run("not found - hard limit is 0", func(t *testing.T) {
		output := "Project ID   Used   Soft   Hard   Warn/Grace\n#42          500    0         0   00 [------]\n"
		limit, found, err := parseXFSProjectHardLimitOutput([]byte(output), 42)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if found || limit != 0 {
			t.Fatalf("expected (0, false), got (%d, %v)", limit, found)
		}
	})

	t.Run("malformed - fewer than 4 fields", func(t *testing.T) {
		output := "Project ID   Used   Soft   Hard   Warn/Grace\n#42          500    0\n"
		_, _, err := parseXFSProjectHardLimitOutput([]byte(output), 42)
		if err == nil {
			t.Fatal("expected error on malformed line with fewer than 4 columns")
		}
	})

	t.Run("malformed - unparseable hard limit column", func(t *testing.T) {
		output := "Project ID   Used   Soft   Hard   Warn/Grace\n#42          500    0   not_a_size   00 [------]\n"
		_, _, err := parseXFSProjectHardLimitOutput([]byte(output), 42)
		if err == nil {
			t.Fatal("expected error on unparseable hard limit")
		}
	})

	t.Run("unit edge - non-1024-multiple via ExpectedEnforcedBytes", func(t *testing.T) {
		// Decimal SI size: 1,000,000 bytes (not a 1024 multiple).
		// ExpectedEnforcedBytes floors 1000000 / 1024 = 976 KB -> 999424 bytes,
		// which is 244 blocks of 4 KiB.
		requestedBytes := int64(1_000_000)
		expectedEnforced := uint64(ExpectedEnforcedBytes(FSTypeXFS, requestedBytes, 4096))
		if expectedEnforced != 999424 {
			t.Fatalf("ExpectedEnforcedBytes(XFS, %d) = %d, want 999424", requestedBytes, expectedEnforced)
		}

		// Tool reports 976 KB for project #42
		output := "Project ID   Used   Soft   Hard   Warn/Grace\n#42          100    0       976   00 [------]\n"
		limit, found, err := parseXFSProjectHardLimitOutput([]byte(output), 42)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !found {
			t.Fatal("expected found=true")
		}
		if limit != expectedEnforced {
			t.Fatalf("parsed limit %d does not match ExpectedEnforcedBytes %d", limit, expectedEnforced)
		}
	})
}
