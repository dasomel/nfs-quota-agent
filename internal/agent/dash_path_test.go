package agent

import (
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

type countingRunner struct{ calls int }

func (c *countingRunner) Run(string, ...string) ([]byte, error) {
	c.calls++
	return []byte("xfs\n"), nil
}

// The start-up path of run must not hand a dash-leading base path to a tool.
func TestStartupRefusesDashBasePath(t *testing.T) {
	r := &countingRunner{}
	t.Cleanup(quota.SetCommandRunnerForTesting(r))
	a := NewQuotaAgent(nil, "-fcenable", "/data", "p")
	if a.detectFilesystemType() == nil {
		t.Error("detection accepted the path")
	}
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4, quota.FSTypeBtrfs} {
		a.fsType = fsType
		if a.checkQuotaAvailable() == nil {
			t.Error(fsType, "start-up check accepted the path")
		}
	}
	if r.calls != 0 {
		t.Error("runner calls:", r.calls)
	}
}
