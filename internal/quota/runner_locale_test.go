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
	"strings"
	"testing"
)

// The one test here that starts a real process: a shell, never a quota tool.
func TestExecRunnerUsesTheCLocale(t *testing.T) {
	t.Setenv("LANG", "de_DE.UTF-8")
	t.Setenv("LANGUAGE", "de:fr")
	t.Setenv("LC_MESSAGES", "pl_PL.UTF-8")
	t.Setenv("NFS_QUOTA_TEST_PASSED_ON", "kept")
	for _, inherited := range []string{"", "cs_CZ.UTF-8"} {
		t.Setenv("LC_ALL", inherited)
		out, err := execCommandRunner{}.Run("sh", "-c", `printf '%s|%s|%s' "$LC_ALL" "$NFS_QUOTA_TEST_PASSED_ON" "${PATH:+path}"`)
		if err != nil {
			t.Fatalf("LC_ALL=%q: %v: %s", inherited, err, out)
		}
		// sh may warn on stderr about the inherited locale it started in.
		if got := string(out); !strings.HasSuffix(got, "C|kept|path") {
			t.Errorf("inherited LC_ALL=%q: child saw %q, want C|kept|path", inherited, got)
		}
	}
}
