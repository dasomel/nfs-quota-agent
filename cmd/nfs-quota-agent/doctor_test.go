package main

import (
	"encoding/json"
	"flag"
	"os"
	"regexp"
	"strings"
	"testing"
)

func flagSetOf(t *testing.T, cmd func(parseFunc)) *flag.FlagSet {
	t.Helper()
	var got *flag.FlagSet
	cmd(func(fs *flag.FlagSet) bool { got = fs; return false })
	return got
}

// The DaemonSet's arguments must work as they are, and mean what they mean to run.
func TestDoctorAcceptsTheAgentsFlags(t *testing.T) {
	doctor, agent := flagSetOf(t, doctorCmd), flagSetOf(t, runAgent)
	agent.VisitAll(func(f *flag.Flag) {
		d := doctor.Lookup(f.Name)
		if d == nil {
			t.Errorf("doctor lacks --%s", f.Name)
		} else if d.DefValue != f.DefValue {
			t.Errorf("--%s defaults to %q, run to %q", f.Name, d.DefValue, f.DefValue)
		}
	})
	chart, err := os.ReadFile("../../charts/nfs-quota-agent/templates/daemonset.yaml")
	if err != nil {
		t.Fatal(err)
	}
	args := regexp.MustCompile(`(?m)^\s+- --([a-z0-9-]+)`).FindAllStringSubmatch(string(chart), -1)
	if len(args) < 10 {
		t.Fatal("chart arguments not found", args)
	}
	for _, a := range args {
		if doctor.Lookup(a[1]) == nil {
			t.Errorf("doctor lacks the chart's --%s", a[1])
		}
	}
}

func TestDoctorExitCodes(t *testing.T) {
	stdout, _, code := runCLI(t, "doctor", "--help")
	if code != 0 || !strings.Contains(stdout, "Exit code: 0") || strings.Contains(stdout, "sync-interval") {
		t.Error(code, stdout)
	}
	for _, args := range [][]string{{"doctor", "--format", "bogus"}, {"doctor", "extra"}, {"doctor", "--nope"}} {
		if stdout, _, code := runCLI(t, args...); code != 2 || stdout != "" {
			t.Error(args, code, stdout)
		}
	}
	stdout, stderr, code := runCLI(t, "doctor", "--format=json", "--nfs-base-path", t.TempDir()+"/none",
		"--sync-interval=30s", "--metrics-addr=:9090", "--process-all-nfs", "--state-dir=/x")
	var doc struct {
		Checks []struct{ ID, Status string } `json:"checks"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil || code != 1 || len(doc.Checks) == 0 || doc.Checks[1].Status != "fail" {
		t.Error(code, err, stdout, stderr)
	}
}

func TestDoctorListsUnusedFlagsAndValidatesThemAsRun(t *testing.T) {
	base := t.TempDir()
	for _, bad := range []string{"--sync-interval=-1s", "--kube-api-qps=0", "--kube-api-burst=0"} {
		stdout, stderr, code := runCLI(t, "doctor", "--nfs-base-path="+base, bad, "--metrics-addr=:9090")
		name, _, _ := strings.Cut(bad, "=")
		if code != 1 || !strings.Contains(stdout, "fail    flags") || !strings.Contains(stdout, name+" must") {
			t.Error(bad, code, stdout)
		}
		if strings.Count(stderr, "doctor does not use:") != 1 || !strings.Contains(stderr, name) ||
			!strings.Contains(stderr, "--metrics-addr") || strings.Contains(stderr, "--nfs-base-path") {
			t.Error(bad, stderr)
		}
	}
	stdout, stderr, _ := runCLI(t, "doctor", "--nfs-base-path="+base)
	if !strings.Contains(stdout, "ok      flags") || strings.Contains(stderr, "does not use") {
		t.Error(stdout, stderr)
	}
}
