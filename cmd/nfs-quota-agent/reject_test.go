package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestHelperMain runs main in a subprocess: flag errors exit the process.
func TestHelperMain(t *testing.T) {
	args := os.Getenv("NFSQA_TEST_ARGS")
	if args == "" {
		return
	}
	os.Args = append([]string{"nfs-quota-agent"}, strings.Split(args, "\x1f")...)
	main()
	os.Exit(0)
}

func runCLI(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	// A command that starts working instead of refusing would never return.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// #nosec G204 G702 -- re-runs this test binary
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperMain$")
	cmd.Env = append(os.Environ(), "NFSQA_TEST_ARGS="+strings.Join(args, "\x1f"), "KUBERNETES_SERVICE_HOST=")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errOut.String(), code
}

func TestInvalidValuesAreRejected(t *testing.T) {
	file := auditFile(t)
	audit := func(args ...string) []string { return append([]string{"audit", "--file", file}, args...) }
	for _, tc := range []struct {
		args []string
		want []string // flag and accepted values
	}{
		{[]string{"status", "--format", "bogus"}, []string{"-format", "table, json"}},
		{[]string{"status", "--format="}, []string{"-format", "table, json"}},
		{[]string{"status", "--format", "JSON"}, []string{"-format", "table, json"}},
		{[]string{"top", "--format=text"}, []string{"-format", "table, json"}},
		{[]string{"top", "-n", "-1"}, []string{"-n", "0 or more"}},
		{[]string{"top", "-n", "ten"}, []string{"-n", "0 or more"}},
		{[]string{"report", "--format=xml"}, []string{"-format", "table, json, yaml, csv"}},
		{audit("--format=yaml"), []string{"-format", "table, json, text"}},
		{audit("--action=bogus"), []string{"-action", "CREATE, UPDATE, DELETE, CLEANUP, ALLOCATE, VERIFY_FAILED, binding_rejected, decision_updated"}},
		{audit("--action=create"), []string{"-action", "CREATE"}},
		{audit("--limit=-1"), []string{"-limit", "0 or more"}},
		{audit("--start=yesterday"), []string{"--start", "RFC3339"}},
		{audit("--end=2026-01-01"), []string{"--end", "RFC3339"}},
		{[]string{"run", "--sync-interval=0s"}, []string{"--sync-interval", "positive duration"}},
		{[]string{"--sync-interval=-1s"}, []string{"--sync-interval", "positive duration"}},
		{[]string{"run", "--enable-auto-cleanup", "--cleanup-interval=0"}, []string{"--cleanup-interval", "positive duration"}},
		{[]string{"run", "--enable-history", "--history-interval=-1m"}, []string{"--history-interval", "positive duration"}},
	} {
		stdout, stderr, code := runCLI(t, tc.args...)
		if code == 0 || stdout != "" {
			t.Errorf("%q: exit %d, stdout %q", tc.args, code, stdout)
		}
		for _, want := range tc.want {
			if !strings.Contains(stderr, want) {
				t.Errorf("%q: no %q in stderr %q", tc.args, want, stderr)
			}
		}
	}
}

// Valid values keep their meaning, including ones that match nothing.
func TestValidValuesStayAccepted(t *testing.T) {
	file := auditFile(t)
	for _, args := range [][]string{
		{"--action=binding_rejected"}, {"--action="}, {"--limit=0"}, {"--pv=absent"},
		{"--audit-log", file},
	} {
		if _, stderr, code := runCLI(t, append([]string{"audit", "--file", file}, args...)...); code != 0 {
			t.Errorf("%q: exit %d, %s", args, code, stderr)
		}
	}
	out, _, code := runCLI(t, "audit", "--audit-log", file, "--action=DELETE", "--format=text")
	if code != 0 || !strings.Contains(out, "pv-b") || strings.Contains(out, "pv-a") {
		t.Errorf("--audit-log: exit %d, %q", code, out)
	}
	// Past validation these fail only for want of a cluster.
	for _, args := range [][]string{
		{"run", "--cleanup-interval=0", "--history-interval=0"},
		{"run", "--enable-auto-cleanup", "--orphan-grace-period=-1h"},
	} {
		if _, stderr, _ := runCLI(t, args...); !strings.Contains(stderr, "Failed to create Kubernetes config") {
			t.Errorf("%q: %s", args, stderr)
		}
	}
}

func TestVersionAndHelpAliases(t *testing.T) {
	for _, arg := range []string{"version", "--version", "-v"} {
		if out, _, code := runCLI(t, arg); code != 0 || out != "nfs-quota-agent version dev\n" {
			t.Errorf("%s: exit %d, %q", arg, code, out)
		}
	}
	for _, arg := range []string{"help", "--help", "-h"} {
		if out, _, code := runCLI(t, arg); code != 0 || !strings.Contains(out, "Commands:") {
			t.Errorf("%s: exit %d, %q", arg, code, out)
		}
	}
	if _, stderr, code := runCLI(t, "bogus"); code != 1 || !strings.Contains(stderr, "Unknown command: bogus") {
		t.Errorf("unknown command: exit %d, %q", code, stderr)
	}
}
