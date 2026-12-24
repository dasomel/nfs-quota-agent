package main

import (
	"strings"
	"testing"
)

// Go's flag stops at the first argument that is not a flag, so everything
// after it used to be dropped without a word.
func TestUnexpectedArgumentsAreRejected(t *testing.T) {
	file := auditFile(t)
	for _, tc := range []struct {
		args  []string
		first string // the argument the message names
		hint  string // the boolean flag the message explains, if any
	}{
		{[]string{"run", "extra"}, "extra", ""},
		{[]string{"run", "--process-all-nfs", "false", "--enable-audit"}, "false", "--process-all-nfs"},
		{[]string{"--enable-ui", "true"}, "true", "--enable-ui"},
		{[]string{"status", "/data"}, "/data", ""},
		{[]string{"status", "--all", "no"}, "no", "--all"},
		{[]string{"top", "5", "-n", "1"}, "5", ""},
		{[]string{"top", "--watch", "false"}, "false", "--watch"},
		{[]string{"report", "--format=csv", "out.csv"}, "out.csv", ""},
		{[]string{"cleanup", "--dry-run", "false", "--force"}, "false", "--dry-run"},
		{[]string{"cleanup", "--dry-run=false", "--force", "now", "later"}, "now", "--force"},
		{[]string{"ui", "start"}, "start", ""},
		{[]string{"audit", "--file", file, "CREATE"}, "CREATE", ""},
		{[]string{"audit", "--file", file, "--", "--fails-only"}, "--fails-only", ""},
		{[]string{"audit", "--file", file, "-"}, "-", ""},
		// A value that spells a flag name is not that flag.
		{[]string{"audit", "--file", file, "--pv", "fails-only", "x"}, "x", ""},
		{[]string{"audit", "--file", file, "--pv", "--action", "x"}, "x", ""},
		{[]string{"completion", "bash", "zsh"}, "zsh", ""},
		{[]string{"version", "please"}, "please", ""},
		{[]string{"--version", "please"}, "please", ""},
		{[]string{"help", "status", "top"}, "top", ""},
	} {
		stdout, stderr, code := runCLI(t, tc.args...)
		if code != 2 || stdout != "" || !strings.Contains(stderr, `unexpected argument "`+tc.first+`"`) {
			t.Errorf("%q: exit %d, stdout %q, stderr %q", tc.args, code, stdout, stderr)
		}
		hinted := strings.Contains(stderr, "boolean flag")
		if hinted != (tc.hint != "") || (hinted && !strings.Contains(stderr, tc.hint+"=false")) {
			t.Errorf("%q: hint for %q in %q", tc.args, tc.hint, stderr)
		}
	}
}

// The refusal is all that changes: correct invocations reach the same code.
func TestArgumentsThatStayAccepted(t *testing.T) {
	file := auditFile(t)
	for _, args := range [][]string{
		{"completion"}, {"completion", "fish"}, {"version"}, {"help"},
		// Not positional arguments; ignored as before.
		{"version", "--help"}, {"completion", "bash", "--x"},
		{"audit", "--file", file, "--fails-only=false", "--"},
	} {
		if _, stderr, code := runCLI(t, args...); code != 0 {
			t.Errorf("%q: exit %d, %s", args, code, stderr)
		}
	}
	// run gets as far as the cluster configuration, its first real step.
	for _, args := range [][]string{
		{"run", "--process-all-nfs=false", "--sync-interval", "5s"},
		{"--process-all-nfs", "--nfs-base-path", "/export"},
	} {
		if _, stderr, _ := runCLI(t, args...); !strings.Contains(stderr, "Failed to create Kubernetes config") {
			t.Errorf("%q: %s", args, stderr)
		}
	}
}
