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
	"os"
	"os/exec"
)

// CommandRunner abstracts external command execution so quota operations
// can be unit tested without invoking real system binaries (xfs_quota,
// setquota, chattr, findmnt, df, repquota, ...).
type CommandRunner interface {
	// Run executes name with args and returns the combined stdout+stderr
	// output, mirroring exec.Cmd.CombinedOutput semantics.
	Run(name string, args ...string) ([]byte, error)
}

// execCommandRunner is the default CommandRunner backed by os/exec.
type execCommandRunner struct{}

// LookPath finds a tool on PATH as Run would. It runs nothing.
func LookPath(name string) (string, error) { return exec.LookPath(name) }

// D2: every tool runs in the C locale. Reason: callers match the English
// header and error text, and quota-tools translates both. LC_ALL overrides
// LANG and the other LC_* variables, gettext ignores LANGUAGE in the C locale,
// and of duplicate Env keys os/exec passes on the last, so an inherited LC_ALL
// loses. Cost: tool output quoted in errors and logs is English, and a tool
// that escapes by locale may treat non-ASCII names differently. Escape hatch:
// none at run time; drop the Env line.
func (execCommandRunner) Run(name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.CombinedOutput()
}

// defaultRunner is the CommandRunner used by every exported function in this
// package. It is package-level (rather than a parameter) so all existing
// exported signatures stay unchanged; tests override it to avoid invoking
// real binaries.
var defaultRunner CommandRunner = execCommandRunner{}
