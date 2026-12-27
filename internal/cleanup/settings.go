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

package cleanup

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// useAgentSettings replaces the flags that were not given by the values the
// agent recorded (quota D5) and returns which those are. refused is why a live
// run may not go on with these settings.
//
// D15: a flag given with another value than the recorded one refuses the run,
// and without a record a live run needs --path. Reason: a wrong value makes
// live projects look unused, and the --path default is not the agent's
// --nfs-base-path default. A record that cannot be read or understood refuses
// too, as it may say that the flags are wrong. Cost: a stale record refuses
// correct flags, and supplies old values to a run without them; next to an
// older agent, or without a state directory, --path must be typed. Escape
// hatch: delete the file if it is stale; --allow-empty-pv-list does not
// override this.
func useAgentSettings(opts *Options) (fromAgent map[string]bool, refused error) {
	fromAgent = map[string]bool{}
	opts.confirmed = false
	rec, found, err := quota.ReadAgentSettings(opts.StateDir)
	if err != nil {
		return fromAgent, fmt.Errorf("cannot use the agent's recorded settings: %w", err)
	}
	if !found {
		if opts.PathGiven {
			return fromAgent, nil
		}
		where := "--state-dir is empty"
		if opts.StateDir != "" {
			where = "no " + quota.AgentSettingsPath(opts.StateDir)
		}
		return fromAgent, fmt.Errorf("--path was not given and the agent has not recorded its settings (%s); pass --path with the agent's --nfs-base-path", where)
	}

	var differ []string
	for _, f := range []struct {
		flag     string
		given    bool
		value    *string
		recorded string
		isPath   bool
	}{
		{"--path", opts.PathGiven, &opts.BasePath, rec.NFSBasePath, true},
		{"--nfs-server-path", opts.NfsServerPathGiven, &opts.NfsServerPath, rec.NFSServerPath, true},
		{"--provisioner-name", opts.ProvisionerNameGiven, &opts.ProvisionerName, rec.ProvisionerName, false},
	} {
		value := *f.value
		if f.isPath {
			value = filepath.Clean(value)
		}
		switch {
		case !f.given:
			fromAgent[f.flag] = true
		case value != f.recorded:
			differ = append(differ, fmt.Sprintf("%s is %q but the agent recorded %q", f.flag, *f.value, f.recorded))
			continue
		}
		*f.value = f.recorded
	}
	if len(differ) > 0 {
		return fromAgent, errors.New(strings.Join(differ, "; ") + " in " + quota.AgentSettingsPath(opts.StateDir) +
			"; drop the flag, or delete that file if it is stale (for example after a rollback to an older agent)")
	}
	opts.confirmed = true
	return fromAgent, nil
}

// recheckAgentSettings reads the record again before a removal: the agent may
// have restarted with other settings while the prompt waited.
func recheckAgentSettings(opts Options) error {
	now := opts
	now.PathGiven, now.NfsServerPathGiven, now.ProvisionerNameGiven = true, true, true
	if _, err := useAgentSettings(&now); err != nil {
		return err
	}
	if now.confirmed != opts.confirmed {
		return errors.New("the agent's recorded settings appeared or disappeared since the run started")
	}
	return nil
}
