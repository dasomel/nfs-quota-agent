package doctor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFileID(t *testing.T) {
	a := filepath.Join(t.TempDir(), "a")
	if err := os.WriteFile(a, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(a, a+"2"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	if ino, links, ok := FileID(fi); !ok || ino == 0 || links != 2 {
		t.Error(ino, links, ok)
	}
}
