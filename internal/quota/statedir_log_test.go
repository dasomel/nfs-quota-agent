package quota

import (
	"os"
	"strings"
	"sync"
	"testing"
)

// A removal whose backup was never written has none to retire.
func TestNoRetireWarningWithoutABackup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	projects, _ := mappingFiles(t, goodProjects, goodProjid)
	state := t.TempDir()
	if err := os.Chmod(state, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(state, 0o755) })
	log := captureLog(t)
	if err := removeLineFromFile(projects, "1:", state); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, projects); got != "2:/b\n" {
		t.Errorf("projects = %q", got)
	}
	if !strings.Contains(log.String(), "proceeding without one") || strings.Contains(log.String(), "cannot be retired") {
		t.Errorf("log = %q", log)
	}
}

// Nor where the retiring itself would fail, as on a read-only file system.
func TestNoRetireWarningWhereRetiringWouldFail(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	projects, _ := mappingFiles(t, goodProjects, goodProjid)
	state := t.TempDir()
	t.Cleanup(func() { _ = os.Chmod(state, 0o755) })
	prev := backupWriteFaultForTest
	t.Cleanup(func() { backupWriteFaultForTest = prev })
	backupWriteFaultForTest = func(string) error {
		if err := os.Chmod(state, 0); err != nil {
			t.Error(err)
		}
		return os.ErrPermission
	}
	log := captureLog(t)
	if err := removeLineFromFile(projects, "1:", state); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "cannot be retired") {
		t.Errorf("log = %q", log)
	}
}

// A backup that is in place although its sync failed was made by this call.
func TestBackupInPlaceAfterAFailedSyncIsRetired(t *testing.T) {
	projects, _ := mappingFiles(t, goodProjects, goodProjid)
	state := t.TempDir()
	prev := renameSyncForTest
	t.Cleanup(func() { renameSyncForTest = prev })
	renameSyncForTest = func(string) error { return os.ErrPermission }
	if err := removeLineFromFile(projects, "1:", state); err != nil {
		t.Fatal(err)
	}
	wantState(t, projects, state, "2:/b\n", "-", goodProjects)
}

// Writes are refused where the state directory cannot be searched, so nothing
// may announce that they go on unlocked.
func TestUnsearchableStateDirIsNotCalledUnlocked(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	for name, stateOf := range map[string]func(t *testing.T, parent string) string{
		"itself": func(_ *testing.T, parent string) string { return parent },
		"parent": func(t *testing.T, parent string) string { return mkdir(t, parent, "state") },
	} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, goodProjects, goodProjid)
			parent := t.TempDir()
			state := stateOf(t, parent)
			if err := os.Chmod(parent, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
			warnUnlockedOnce = sync.Once{}
			log := captureLog(t)
			if err := AddProject("/c", "c", 11, projects, projid, state); err == nil {
				t.Fatal("the write was not refused")
			}
			if strings.Contains(log.String(), "without a lock") {
				t.Errorf("log = %q", log)
			}
		})
	}
}
