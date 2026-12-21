// Copyright 2026 dasomel
// SPDX-License-Identifier: Apache-2.0
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T, versions, tcp string) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{"sys/kernel/osrelease": "6.12-test\n", "modules": "nfsd 123 1 - Live 0x0\n", "fs/nfsd/versions": versions, "net/tcp": "header\n" + tcp, "net/tcp6": "header\n"}
	for n, v := range files {
		p := filepath.Join(root, n)
		if e := os.MkdirAll(filepath.Dir(p), 0755); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(p, []byte(v), 0600); e != nil {
			t.Fatal(e)
		}
	}
	return root
}
func TestEnabledMinorVersionsRaiseHighFinding(t *testing.T) {
	r := check(fixture(t, "+3 +4 +4.1 +4.2\n", ""))
	if r.NFSv41 != "enabled" || r.NFSv42 != "enabled" {
		t.Fatalf("unexpected protocol state: %#v", r)
	}
	for _, f := range r.Findings {
		if f.Code == "NFSV4_MINOR_ENABLED" && f.Severity == "high" {
			return
		}
	}
	t.Fatal("expected high-severity finding")
}
func TestDisabledMinorVersionsDoNotRaiseHighFinding(t *testing.T) {
	r := check(fixture(t, "+3 +4 -4.1 -4.2\n", ""))
	for _, f := range r.Findings {
		if f.Code == "NFSV4_MINOR_ENABLED" {
			t.Fatalf("unexpected finding: %#v", f)
		}
	}
}
func TestListenerDoesNotClaimExternalExposure(t *testing.T) {
	line := "0: 00000000:0801 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 123\n"
	r := check(fixture(t, "+3 -4.1 -4.2\n", line))
	if r.TCP2049 != "listening" || len(r.Listeners) != 1 {
		t.Fatalf("listener missing: %#v", r)
	}
	for _, f := range r.Findings {
		if f.Code == "TCP2049_LISTENING" && strings.Contains(f.Message, "remote reachability is not established") {
			return
		}
	}
	t.Fatal("listener finding must explain exposure limitation")
}
func TestMissingProcDataIsUnknown(t *testing.T) {
	r := check(filepath.Join(t.TempDir(), "missing"))
	if r.NFSDModule != "unknown" || r.NFSDState != "unknown" || r.TCP2049 != "unknown" {
		t.Fatalf("missing data must remain unknown: %#v", r)
	}
}
func TestMalformedProtocolIsUnknown(t *testing.T) {
	if got := state("+4.1x", "4.1"); got != "unknown" {
		t.Fatalf("got %q", got)
	}
}
