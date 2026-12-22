// Copyright 2026 dasomel
// SPDX-License-Identifier: Apache-2.0
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	tcpHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	listenRow = "0: 00000000:0801 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 123\n"
)

func write(t *testing.T, root, name, content string) {
	t.Helper()
	p := filepath.Join(root, name)
	if e := os.MkdirAll(filepath.Dir(p), 0755); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(p, []byte(content), 0600); e != nil {
		t.Fatal(e)
	}
}
func finding(r Report, code string) *Finding {
	for i := range r.Findings {
		if r.Findings[i].Code == code {
			return &r.Findings[i]
		}
	}
	return nil
}
func fixture(t *testing.T, versions, tcp string) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{"sys/kernel/osrelease": "6.12-test\n", "modules": "nfsd 123 1 - Live 0x0\n", "fs/nfsd/versions": versions, "1/net/tcp": tcpHeader + tcp, "1/net/tcp6": tcpHeader}
	for n, v := range files {
		write(t, root, n, v)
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
	r := check(fixture(t, "+3 -4.1 -4.2\n", listenRow))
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
func TestVersionStates(t *testing.T) {
	for _, c := range []struct {
		name, versions, state, code, severity string
	}{
		{"empty", "", "unknown", "NFSD_STATE_UNKNOWN", "unknown"},
		{"garbage", "garbage\n", "unknown", "NFSD_STATE_UNKNOWN", "unknown"},
		{"disabled and missing", "+3 +4 -4.1\n", "unknown", "NFSD_STATE_UNKNOWN", "unknown"},
		{"missing and disabled", "+3 +4 -4.2\n", "unknown", "NFSD_STATE_UNKNOWN", "unknown"},
		{"both disabled", "+3 +4 -4.1 -4.2\n", "no enabled NFSv4.1/4.2 detected", "NO_INDICATOR", "info"},
		{"enabled and missing", "+4.1\n", "NFSv4.1/4.2 enabled", "NFSV4_MINOR_ENABLED", "high"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := check(fixture(t, c.versions, ""))
			f := finding(r, c.code)
			if r.NFSDState != c.state || f == nil || f.Severity != c.severity || len(r.Findings) != 1 {
				t.Fatalf("got %#v", r)
			}
		})
	}
}
func TestEnabledFindingIsConfigurationOnly(t *testing.T) {
	f := finding(check(fixture(t, "+4.1 +4.2\n", "")), "NFSV4_MINOR_ENABLED")
	if f == nil || !strings.Contains(f.Message, "not proof of a running server") {
		t.Fatalf("got %#v", f)
	}
}
func TestListenersComeFromPID1Namespace(t *testing.T) {
	for _, c := range []struct {
		name, pid1, self, want string
	}{
		{"pid1 listening", listenRow, "", "listening"},
		{"only reader listening", "", listenRow, "not-listening"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := fixture(t, "-4.1 -4.2\n", c.pid1)
			write(t, root, "net/tcp", tcpHeader+c.self)
			write(t, root, "net/tcp6", tcpHeader)
			if r := check(root); r.TCP2049 != c.want {
				t.Fatalf("got %#v", r)
			}
		})
	}
	t.Run("no fallback", func(t *testing.T) {
		root := fixture(t, "-4.1 -4.2\n", "")
		if e := os.RemoveAll(filepath.Join(root, "1")); e != nil {
			t.Fatal(e)
		}
		write(t, root, "net/tcp", tcpHeader+listenRow)
		if r := check(root); r.TCP2049 != "unknown" || finding(r, "TCP2049_UNKNOWN") == nil {
			t.Fatalf("got %#v", r)
		}
	})
}
func TestListenerTables(t *testing.T) {
	missing := func(t *testing.T, p string) {
		if e := os.Remove(p); e != nil {
			t.Fatal(e)
		}
	}
	loop := func(t *testing.T, p string) {
		missing(t, p)
		if e := os.Symlink(filepath.Base(p), p); e != nil {
			t.Fatal(e)
		}
	}
	unreadable := func(t *testing.T, p string) {
		missing(t, p)
		if e := os.Mkdir(p, 0755); e != nil {
			t.Fatal(e)
		}
	}
	content := func(s string) func(*testing.T, string) {
		return func(t *testing.T, p string) {
			if e := os.WriteFile(p, []byte(s), 0600); e != nil {
				t.Fatal(e)
			}
		}
	}
	for _, c := range []struct {
		name, tcp, file string
		mutate          func(*testing.T, string)
		want            string
		unknown         bool
	}{
		{"truncated row", "0: 00000000:0801\n", "", nil, "unknown", true},
		{"bad local address", "0: 00000000 00000000:0000 0A\n", "", nil, "unknown", true},
		{"short state", "0: 00000000:0801 00000000:0000 0\n", "", nil, "unknown", true},
		{"long state", "0: 00000000:0801 00000000:0000 0A0A\n", "", nil, "unknown", true},
		{"non-hex state", "0: 00000000:0801 00000000:0000 ZZ\n", "", nil, "unknown", true},
		{"short port", "0: 00000000:801 00000000:0000 0A\n", "", nil, "unknown", true},
		{"junk row", "junk a:b c d\n", "", nil, "unknown", true},
		{"tcp6 open error", "", "tcp6", loop, "unknown", true},
		{"header-less", "", "tcp", content("garbage\n"), "unknown", true},
		{"header-less listener", "", "tcp", content(listenRow), "listening", true},
		{"empty file", "", "tcp", content(""), "unknown", true},
		{"tcp missing", "", "tcp", missing, "unknown", true},
		{"tcp6 missing", "", "tcp6", missing, "not-listening", false},
		{"tcp6 unreadable", "", "tcp6", unreadable, "unknown", true},
		{"listener and broken tcp6", listenRow, "tcp6", unreadable, "listening", true},
		{"listener and truncated row", "1: trunc\n" + listenRow, "", nil, "listening", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := fixture(t, "-4.1 -4.2\n", c.tcp)
			if c.mutate != nil {
				c.mutate(t, filepath.Join(root, "1/net", c.file))
			}
			r := check(root)
			if r.TCP2049 != c.want || (finding(r, "TCP2049_UNKNOWN") != nil) != c.unknown {
				t.Fatalf("got %#v", r)
			}
			if (finding(r, "TCP2049_LISTENING") != nil) != (c.want == "listening") {
				t.Fatalf("listening finding: %#v", r)
			}
			if (finding(r, "NO_INDICATOR") != nil) != (c.want == "not-listening") {
				t.Fatalf("NO_INDICATOR: %#v", r)
			}
		})
	}
}
func TestUnreadableModulesSuppressesNoIndicator(t *testing.T) {
	root := fixture(t, "-4.1 -4.2\n", "")
	if e := os.Remove(filepath.Join(root, "modules")); e != nil {
		t.Fatal(e)
	}
	r := check(root)
	if finding(r, "NO_INDICATOR") != nil || finding(r, "NFSD_MODULE_UNKNOWN") == nil {
		t.Fatalf("got %#v", r)
	}
}
func TestNoIndicatorNamesNamespaceLimit(t *testing.T) {
	f := finding(check(fixture(t, "-4.1 -4.2\n", "")), "NO_INDICATOR")
	if f == nil || !strings.Contains(f.Message, "other namespaces are not covered") {
		t.Fatalf("got %#v", f)
	}
}
func TestUnavailableHostDataSuppressesNoIndicator(t *testing.T) {
	for _, c := range []struct {
		name, file, code string
		directory        bool
	}{
		{"kernel release missing", "sys/kernel/osrelease", "KERNEL_RELEASE_UNKNOWN", false},
		{"versions missing", "fs/nfsd/versions", "NFSD_STATE_UNKNOWN", false},
		{"versions unreadable", "fs/nfsd/versions", "NFSD_STATE_UNKNOWN", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := fixture(t, "-4.1 -4.2\n", "")
			p := filepath.Join(root, c.file)
			if e := os.Remove(p); e != nil {
				t.Fatal(e)
			}
			if c.directory {
				if e := os.Mkdir(p, 0755); e != nil {
					t.Fatal(e)
				}
			}
			r := check(root)
			if finding(r, c.code) == nil || finding(r, "NO_INDICATOR") != nil {
				t.Fatalf("got %#v", r)
			}
		})
	}
}
