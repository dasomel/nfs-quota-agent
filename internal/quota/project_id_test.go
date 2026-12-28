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
	"path/filepath"
	"testing"
)

// What is not a real directory has no project ID, on every system.
func TestDirectoryProjectIDRefusesLinksAndFiles(t *testing.T) {
	base := t.TempDir()
	file, link := filepath.Join(base, "file"), filepath.Join(base, "link")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, link, filepath.Join(base, "missing")} {
		if id, err := DirectoryProjectID(path); err == nil {
			t.Errorf("DirectoryProjectID(%s) = %d, want an error", filepath.Base(path), id)
		}
	}
}

func TestSetProjectIDReaderForTesting(t *testing.T) {
	restore := SetProjectIDReaderForTesting(func(string) (uint32, error) { return 7, nil })
	if id, err := DirectoryProjectID("x"); id != 7 || err != nil {
		t.Fatalf("stubbed = %d, %v", id, err)
	}
	restore()
	if _, err := DirectoryProjectID(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("not restored")
	}
}
