// Copyright 2026 dasomel
// SPDX-License-Identifier: Apache-2.0
// Read-only NFS host security preflight; no host configuration is modified.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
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
func ports(root string) ([]string, error) {
	out := []string{}
	for _, n := range []string{"tcp", "tcp6"} {
		f, e := os.Open(filepath.Clean(filepath.Join(root, n)))
		if e != nil {
			if n == "tcp" {
				return nil, e
			}
			continue
		}
		sc := bufio.NewScanner(f)
		line := 0
		for sc.Scan() {
			line++
			if line == 1 {
				continue
			}
			a := strings.Fields(sc.Text())
			if len(a) < 4 {
				continue
			}
			p := strings.Split(a[1], ":")
			if len(p) == 2 && p[1] == "0801" && a[3] == "0A" {
				out = append(out, n+":"+a[1])
			}
		}
		e = sc.Err()
		_ = f.Close()
		if e != nil {
			return nil, e
		}
	}
	return out, nil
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
		r.NFSDState = "no enabled NFSv4.1/4.2 detected"
		r.NFSv41 = state(s, "4.1")
		r.NFSv42 = state(s, "4.2")
		if r.NFSv41 == "enabled" || r.NFSv42 == "enabled" {
			r.NFSDState = "active"
			r.Findings = append(r.Findings, Finding{"high", "NFSV4_MINOR_ENABLED", "NFSv4.1 or NFSv4.2 is enabled; verify vendor patch status."})
		}
	}
	ls, e := ports(filepath.Join(root, "net"))
	if e != nil {
		r.Findings = append(r.Findings, Finding{"unknown", "TCP2049_UNKNOWN", "Cannot inspect procfs TCP listener tables."})
	} else if len(ls) == 0 {
		r.TCP2049 = "not-listening"
	} else {
		r.TCP2049 = "listening"
		r.Listeners = ls
		r.Findings = append(r.Findings, Finding{"info", "TCP2049_LISTENING", "TCP/2049 listens locally; remote reachability is not established."})
	}
	if r.KernelRelease == "" {
		r.Findings = append(r.Findings, Finding{"unknown", "KERNEL_RELEASE_UNKNOWN", "Cannot read host kernel release."})
	}
	if len(r.Findings) == 0 {
		r.Findings = append(r.Findings, Finding{"info", "NO_INDICATOR", "No enabled NFSv4.1/4.2 endpoint detected; this is not patch verification."})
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
