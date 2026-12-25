// Package doctor checks whether a host and an agent configuration can enforce
// quotas. It only reads: it never writes a file, sets a limit, loads a module or
// changes a cluster object.
//
// D1: every external command goes through the check functions internal/quota
// already runs at agent start, so doctor and the agent cannot disagree and no
// new command line runs privileged. Cost: what those functions do not report
// is read from files. Escape hatch: add a command in internal/quota and extend
// TestCommandAllowList after review.
package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"
)

// Status is the outcome of one check. Only Fail makes the command exit 1.
type Status string

// The statuses a check can have.
const (
	OK      Status = "ok"
	Warn    Status = "warn"
	Fail    Status = "fail"
	Skipped Status = "skipped"
)

const (
	docNotEnforced       = "docs/troubleshooting.md#limitsnotenforced"
	docEnforcementFailed = "docs/troubleshooting.md#enforcementfailed"
	docPastLimit         = "docs/troubleshooting.md#a-write-goes-past-the-limit"
	docNoStatus          = "docs/troubleshooting.md#a-pv-with-no-status-at-all"
)

// Check is one finding. Fix and Doc are null when there is nothing to do.
type Check struct {
	ID      string  `json:"id"`
	Status  Status  `json:"status"`
	Finding string  `json:"finding"`
	Fix     *string `json:"fix"`
	Doc     *string `json:"doc"`
}

// Mount is the mount that holds the base path, from /proc/self/mountinfo.
type Mount struct {
	MountPoint   string `json:"mountPoint"`
	Device       string `json:"device"`
	FSType       string `json:"fsType"`
	Root         string `json:"root"` // the directory of the filesystem mounted there
	Options      string `json:"options"`
	SuperOptions string `json:"superOptions"`
}

// Host is what was learned about where doctor runs; null means unknown.
type Host struct {
	Hostname      *string `json:"hostname"`
	KernelRelease *string `json:"kernelRelease"`
	Filesystem    *string `json:"filesystem"`
	Mount         *Mount  `json:"mount"`
}

// Report is the result of all checks.
type Report struct {
	Timestamp time.Time `json:"timestamp"`
	Host      Host      `json:"host"`
	Checks    []Check   `json:"checks"`
}

// Failed reports whether any check failed.
func (r Report) Failed() bool {
	for _, c := range r.Checks {
		if c.Status == Fail {
			return true
		}
	}
	return false
}

// Options are the agent's settings being checked.
type Options struct {
	NFSBasePath, NFSServerPath string
	ProjectsFile, ProjidFile   string
	ProvisionerName            string
	ProcessAllNFS              bool
	HAActiveFile               string
	// FlagsError is what run's own flag validation says about the flags given.
	FlagsError error
}

// Env is everything doctor reads from, so tests can replace it.
type Env struct {
	Root     string // where /proc, /sys, /lib/modules, /etc/exports and /var/lib/nfs are
	LookPath func(string) (string, error)
	FileID   func(os.FileInfo) (inode, links uint64, ok bool)
	Client   func() (kubernetes.Interface, error)
	Hostname func() (string, error)
	Now      func() time.Time
}

// apiTimeout bounds each API request; a variable so tests can shorten it.
var apiTimeout = 5 * time.Second

type run struct {
	ctx  context.Context
	opts Options
	env  Env
	host Host

	baseOK   bool
	fsType   string // "" unless the agent supports it
	enforced bool
	cluster  cluster
}

func (r *run) read(name string) ([]byte, error) {
	// #nosec G304 -- fixed system files under Root, opened for reading only
	return os.ReadFile(filepath.Join(r.env.Root, name))
}

func result(status Status, finding string) Check { return Check{Status: status, Finding: finding} }

func (c Check) with(fix, doc string) Check {
	if fix != "" {
		c.Fix = &fix
	}
	if doc != "" {
		c.Doc = &doc
	}
	return c
}

// Run performs all checks in order; a check that depends on a failed one is
// skipped.
func Run(ctx context.Context, opts Options, env Env) Report {
	r := &run{ctx: ctx, opts: opts, env: env}
	report := Report{Timestamp: env.Now()}
	if name, err := env.Hostname(); err == nil {
		r.host.Hostname = &name
	}
	if b, err := r.read("proc/sys/kernel/osrelease"); err == nil {
		release := trim(b)
		r.host.KernelRelease = &release
	}

	for _, step := range []struct {
		id    string
		check func() Check
	}{
		{"flags", r.flags},
		{"base-path", r.basePath},
		{"filesystem", r.filesystem},
		{"tools", r.tools},
		{"enforcement", r.enforcement},
		{"kernel-modules", r.kernelModules},
		{"btrfs-subvolumes", r.btrfsSubvolumes},
		{"export-options", r.exportOptions},
		{"server-path", r.serverPath},
		{"mapping-files", r.mappingFiles},
		{"node-label", r.nodeLabel},
	} {
		c := step.check()
		c.ID = step.id
		report.Checks = append(report.Checks, c)
	}
	report.Host = r.host
	return report
}

func (r *run) flags() Check {
	if err := r.opts.FlagsError; err != nil {
		return result(Fail, "the agent would not start: "+strings.ReplaceAll(err.Error(), "\n", "; ")).
			with("Correct the flag in the agent's arguments.", docNoStatus)
	}
	return result(OK, "the values of run's validated flags are accepted")
}
