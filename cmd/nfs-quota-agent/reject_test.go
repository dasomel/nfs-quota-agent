package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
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

// cliTimeout only stops a command that starts working instead of refusing, and
// so would never return. It is far above what a loaded machine needs to start
// the race-built binary.
const cliTimeout = time.Minute

func runCLI(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	timeout := cliTimeout
	if deadline, ok := t.Deadline(); ok {
		// Fail here, naming the command, before go test panics.
		timeout = min(timeout, time.Until(deadline)*9/10)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// #nosec G204 G702 -- re-runs this test binary
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperMain$")
	cmd.Env = append(os.Environ(), "NFSQA_TEST_ARGS="+strings.Join(args, "\x1f"), "KUBERNETES_SERVICE_HOST=")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	// A killed command has exit code -1, which would read as a wrong answer.
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("%q: timed out after %s; stdout %q, stderr %q",
			args, timeout.Round(time.Millisecond), out.String(), errOut.String())
	}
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

// help <command> is what <command> --help prints.
func TestHelpForACommand(t *testing.T) {
	general, _, _ := runCLI(t, "help")
	same := func(args, as []string) {
		t.Helper()
		out, errOut, code := runCLI(t, args...)
		wantOut, wantErr, _ := runCLI(t, as...)
		if code != 0 || out != wantOut || errOut != wantErr {
			t.Errorf("%q: exit %d, %q %q; want as %q: %q %q", args, code, out, errOut, as, wantOut, wantErr)
		}
	}
	for _, c := range commands() {
		as := []string{c.name, "--help"}
		if c.name == "completion" { // it has no --help; bare, it prints its usage
			as = []string{c.name}
		}
		same([]string{"help", c.name}, as)
	}
	same([]string{"--help", "status"}, []string{"status", "--help"})
	same([]string{"-h", "status"}, []string{"status", "--help"})
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help", ""}, {"help", "--zzz"}} {
		if out, errOut, code := runCLI(t, args...); code != 0 || out != general || errOut != "" {
			t.Errorf("%q: exit %d, %q %q", args, code, out, errOut)
		}
	}
	out, errOut, code := runCLI(t, "help", "bogus")
	if code != 1 || !strings.Contains(errOut, "Unknown command: bogus") || !strings.Contains(out, "Commands:") {
		t.Errorf("help bogus: exit %d, %q %q", code, out, errOut)
	}
	if _, errOut, code := runCLI(t, "help", "status", "top"); code != 2 || !strings.Contains(errOut, `"top"`) {
		t.Errorf("help status top: exit %d, %q", code, errOut)
	}
}

// An empty value, as from an unset $FMT, means what it meant before values were
// checked. status and top had no --format then, so they still refuse it.
func TestEmptyEnumValue(t *testing.T) {
	file := auditFile(t)
	audit := func(args ...string) string {
		return capture(t, &os.Stdout, func() { runAudit(append([]string{"--file", file}, args...)) })
	}
	for _, tc := range []struct{ args, as []string }{
		{[]string{"--format="}, []string{"--format=text"}},
		{[]string{"--action="}, nil},
		{[]string{"--action=CREATE", "--action="}, nil},
		{[]string{"--action=", "--action=DELETE"}, []string{"--action=DELETE"}},
	} {
		if _, errOut, code := runCLI(t, append([]string{"audit", "--file", file}, tc.args...)...); code != 0 {
			t.Errorf("audit %q: exit %d, %s", tc.args, code, errOut)
			continue
		}
		if got, want := audit(tc.args...), audit(tc.as...); got != want {
			t.Errorf("audit %q: %q, want %q", tc.args, got, want)
		}
	}
	if _, errOut, code := runCLI(t, "report", "--path", t.TempDir(), "--format="); code == 2 {
		t.Errorf("report --format=: exit %d, %s", code, errOut)
		return
	}
	base := statusFixture(t, fakeBtrfs{})
	report := func(args ...string) string {
		out := capture(t, &os.Stdout, func() { runReport(parseArgs(append([]string{"--path", base}, args...))) })
		return regexp.MustCompile(`(?m)^(Generated:|  (Total|Used|Available):).*$`).ReplaceAllString(out, "")
	}
	if got, want := report("--format="), report(); got != want {
		t.Errorf("report --format=: %q, want %q", got, want)
	}
}
