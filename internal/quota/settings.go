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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// D5: the agent writes the settings it computes local paths with to the state
// directory, where the cleanup command reads them (#316).
//
// Reason: with another --path, --nfs-server-path or --provisioner-name the
// command makes live projects look unused, and it cannot ask the agent what
// these are. The file only supplies values that would otherwise be flags and
// is validated like them; nothing in it is run. It is replaced atomically, like
// a backup (D4), and removed when it cannot be: a record of earlier settings
// would be taken for the current ones.
//
// Cost: the record is only as right as the agent's own flags, and it outlives
// an agent that does not write one (an older release after a rollback, one
// restarted with another --state-dir or an empty one). Escape hatch: delete the
// file.
const agentSettingsName = "agent-settings.json"

const agentSettingsVersion = 1

// AgentSettings is the content of the file. Fields a reader does not know are
// ignored.
type AgentSettings struct {
	Version         int    `json:"version"`
	NFSBasePath     string `json:"nfsBasePath"`
	NFSServerPath   string `json:"nfsServerPath"`
	ProvisionerName string `json:"provisionerName"`
}

// AgentSettingsPath is where the settings are kept under stateDir.
func AgentSettingsPath(stateDir string) string {
	return filepath.Join(stateDir, agentSettingsName)
}

// ErrStaleSettings means that a record of earlier settings could be neither
// replaced nor removed.
var ErrStaleSettings = errors.New("an earlier record remains, delete it")

// removeSettingsForTest is os.Remove outside tests.
var removeSettingsForTest = os.Remove

// WriteAgentSettings records s, its paths cleaned, under stateDir. On an error
// no record is left, unless it wraps ErrStaleSettings.
func WriteAgentSettings(stateDir string, s AgentSettings) error {
	path := AgentSettingsPath(stateDir)
	err := writeAgentSettings(path, s)
	if err != nil {
		if rmErr := removeSettingsForTest(path); rmErr != nil && !absent(rmErr) {
			// A read-only file system gives EROFS for a file that is not
			// there as well.
			if _, statErr := os.Lstat(path); statErr == nil {
				return errors.Join(err, fmt.Errorf("%w: %w", ErrStaleSettings, rmErr))
			}
		}
	}
	return err
}

func writeAgentSettings(path string, s AgentSettings) error {
	// JSON would replace the bytes, and cleanup would read another value.
	for _, v := range []string{s.NFSBasePath, s.NFSServerPath, s.ProvisionerName} {
		if !utf8.ValidString(v) {
			return fmt.Errorf("%q cannot be recorded: not valid UTF-8", v)
		}
	}
	// Cleaning may drop only trailing slashes from the server path: PV paths are
	// matched against it as text (pvpath.ToLocal).
	if server := filepath.Clean(s.NFSServerPath); server != s.NFSServerPath && server != strings.TrimRight(s.NFSServerPath, "/") {
		return fmt.Errorf("nfsServerPath %q cannot be recorded: write it as %q", s.NFSServerPath, server)
	}
	s.Version = agentSettingsVersion
	s.NFSBasePath, s.NFSServerPath = filepath.Clean(s.NFSBasePath), filepath.Clean(s.NFSServerPath)
	if err := s.validate(); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// #nosec G301 G703 -- the operator-configured state directory, as for the backups
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	_, err = saveBackup(path, append(data, '\n'))
	return err
}

// ReadAgentSettings returns the settings recorded under stateDir. found is
// false, without an error, if there is no record or stateDir is empty.
func ReadAgentSettings(stateDir string) (s AgentSettings, found bool, err error) {
	if stateDir == "" {
		return s, false, nil
	}
	path := AgentSettingsPath(stateDir)
	// #nosec G304 G703 -- a fixed name in the operator-configured state directory
	data, err := os.ReadFile(path)
	if absent(err) {
		return s, false, nil
	}
	if err != nil {
		return s, false, err
	}
	err = json.Unmarshal(data, &s)
	switch {
	case err != nil:
	case s.Version != agentSettingsVersion:
		err = fmt.Errorf("unknown format version %d", s.Version)
	default:
		err = s.validate()
	}
	if err != nil {
		return AgentSettings{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return s, true, nil
}

func (s AgentSettings) validate() error {
	for _, f := range []struct{ name, path string }{{"nfsBasePath", s.NFSBasePath}, {"nfsServerPath", s.NFSServerPath}} {
		if !filepath.IsAbs(f.path) || filepath.Clean(f.path) != f.path {
			return fmt.Errorf("%s %q is not a clean absolute path", f.name, f.path)
		}
	}
	if s.ProvisionerName == "" {
		return errors.New("provisionerName is empty")
	}
	return nil
}
