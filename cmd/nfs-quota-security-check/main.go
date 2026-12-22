// Copyright 2026 dasomel
// SPDX-License-Identifier: Apache-2.0
// Read-only NFS host security preflight; no host configuration is modified.
package main

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type Finding struct {
	Severity string
	Code     string
	Message  string
}
type Report struct {
	KernelRelease string
	NFSDModule    string
	NFSDState     string
	NFSv41        string
	NFSv42        string
	TCP2049       string
	Listeners     []string
	Findings      []Finding
	Note          string
}

func read(p string) (string, error) { b, e := os.ReadFile(filepath.Clean(p)); return string(b), e }
func state(s, v string) string {
	for _, x := range strings.Fields(s) {
		if x == "+"+v {
			return "enabled"
		}
		if x == "-"+v {
			return "disabled"
		}
	}
	return "unknown"
}

// ports returns any listeners found even when err is non-nil; an empty result
// only means "not listening" when err is nil.
func ports(root string) ([]string, error) {
	out := []string{}
	var err error
	for _, n := range []string{"tcp", "tcp6"} {
		f, e := os.Open(filepath.Clean(filepath.Join(root, n)))
		if e != nil {
			// tcp6 is legitimately absent when IPv6 is off.
			if n == "tcp" || !errors.Is(e, fs.ErrNotExist) {
				err = e
			}
			continue
		}
		sc := bufio.NewScanner(f)
		line := 0
		for sc.Scan() {
			line++
			if line == 1 {
				if strings.Contains(sc.Text(), "local_address") {
					continue
				}
				err = fmt.Errorf("%s: missing header", n)
			}
			a := strings.Fields(sc.Text())
			if len(a) == 0 {
				continue
			}
			if len(a) < 4 {
				err = fmt.Errorf("%s: malformed row %d", n, line)
				continue
			}
			addr, port, _ := strings.Cut(a[1], ":")
			if _, e := hex.DecodeString(addr + port + a[3]); e != nil || addr == "" || len(port) != 4 || len(a[3]) != 2 {
				err = fmt.Errorf("%s: malformed local address or state on row %d", n, line)
				continue
			}
			if port == "0801" && a[3] == "0A" {
				out = append(out, n+":"+a[1])
			}
		}
		if e = sc.Err(); e != nil {
			err = e
		} else if line == 0 {
			err = fmt.Errorf("%s: missing header", n)
		}
		_ = f.Close()
	}
	return out, err
}
func check(root string) Report {
	r := Report{NFSDModule: "unknown", NFSDState: "unknown", NFSv41: "unknown", NFSv42: "unknown", TCP2049: "unknown", Findings: []Finding{}, Note: "Kernel release alone cannot establish CVE-2026-99362 patch status; verify the vendor kernel package and advisory."}
	if s, e := read(filepath.Join(root, "sys/kernel/osrelease")); e == nil {
		r.KernelRelease = strings.TrimSpace(s)
	}
	if s, e := read(filepath.Join(root, "modules")); e == nil {
		r.NFSDModule = "not-listed (may be built-in)"
		for _, l := range strings.Split(s, "\n") {
			if strings.HasPrefix(l, "nfsd ") {
				r.NFSDModule = "loaded"
				break
			}
		}
	}
	s, e := read(filepath.Join(root, "fs/nfsd/versions"))
	if e != nil {
		r.Findings = append(r.Findings, Finding{"unknown", "NFSD_STATE_UNKNOWN", "Cannot read procfs NFS server versions; absence does not prove safety."})
	} else {
		r.NFSv41 = state(s, "4.1")
		r.NFSv42 = state(s, "4.2")
		if r.NFSv41 == "enabled" || r.NFSv42 == "enabled" {
			r.NFSDState = "NFSv4.1/4.2 enabled"
			r.Findings = append(r.Findings, Finding{"high", "NFSV4_MINOR_ENABLED", "NFSv4.1 or NFSv4.2 is enabled in the configuration, which is not proof of a running server; verify vendor patch status."})
		} else if r.NFSv41 == "disabled" && r.NFSv42 == "disabled" {
			r.NFSDState = "no enabled NFSv4.1/4.2 detected"
		} else {
			r.Findings = append(r.Findings, Finding{"unknown", "NFSD_STATE_UNKNOWN", "NFS server versions lack a recognizable NFSv4.1/4.2 state; this does not prove safety."})
		}
	}
	// <proc-root>/net links to self/net, the reader's network namespace; in a
	// container with host procfs mounted only PID 1's tables are the host's.
	ls, e := ports(filepath.Join(root, "1/net"))
	if e != nil {
		r.Findings = append(r.Findings, Finding{"unknown", "TCP2049_UNKNOWN", "Cannot fully inspect procfs TCP listener tables."})
	}
	if len(ls) > 0 {
		r.TCP2049 = "listening"
		r.Listeners = ls
		r.Findings = append(r.Findings, Finding{"info", "TCP2049_LISTENING", "TCP/2049 listens locally; remote reachability is not established."})
	} else if e == nil {
		r.TCP2049 = "not-listening"
	}
	if r.NFSDModule == "unknown" {
		r.Findings = append(r.Findings, Finding{"unknown", "NFSD_MODULE_UNKNOWN", "Cannot read the procfs module list."})
	}
	if r.KernelRelease == "" {
		r.Findings = append(r.Findings, Finding{"unknown", "KERNEL_RELEASE_UNKNOWN", "Cannot read host kernel release."})
	}
	if len(r.Findings) == 0 {
		r.Findings = append(r.Findings, Finding{"info", "NO_INDICATOR", "No enabled NFSv4.1/4.2 or TCP/2049 listener detected in the inspected network namespace; other namespaces are not covered and this is not patch verification."})
	}
	return r
}
func main() {
	root := flag.String("proc-root", "/proc", "procfs root; use host procfs in containers")
	js := flag.Bool("json", false, "emit JSON")
	flag.Parse()
	r := check(*root)
	if *js {
		e := json.NewEncoder(os.Stdout)
		e.SetIndent("", "  ")
		if x := e.Encode(r); x != nil {
			fmt.Fprintln(os.Stderr, x)
			os.Exit(2)
		}
		return
	}
	fmt.Printf("NFS host security preflight\nKernel: %s\nnfsd module: %s\nnfsd state: %s\nNFSv4.1: %s\nNFSv4.2: %s\nTCP/2049: %s\n", r.KernelRelease, r.NFSDModule, r.NFSDState, r.NFSv41, r.NFSv42, r.TCP2049)
	for _, f := range r.Findings {
		fmt.Printf("[%s] %s: %s\n", f.Severity, f.Code, f.Message)
	}
	fmt.Println("NOTE:", r.Note)
}
