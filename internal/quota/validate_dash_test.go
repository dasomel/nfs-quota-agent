package quota

import (
	"strings"
	"testing"
)

// A value beginning with '-' is read as options by the quota tools.
func TestValidateQuotaArgRejectsLeadingDash(t *testing.T) {
	for _, v := range []string{"-x", "-fcenable", "--help", "-"} {
		err := validateQuotaArg("basePath", v)
		if err == nil || !strings.Contains(err.Error(), "begins with '-'") {
			t.Errorf("%q: %v", v, err)
		}
		r := &fakeRunner{}
		withFakeRunner(t, r)
		for name, call := range map[string]func() error{
			"xfs check":   func() error { return CheckXFSQuotaAvailable(v) },
			"ext4 check":  func() error { return CheckExt4QuotaAvailable(v) },
			"btrfs check": func() error { return CheckBtrfsQuotaAvailable(v) },
			"enforcement": func() error { return CheckEnforcement(FSTypeXFS, v) },
			"detect":      func() error { _, err := DetectFSTypeWithFindmnt(v); return err },
			"remove":      func() error { return RemoveQuotaByID("/data", FSTypeXFS, v) },
		} {
			if call() == nil {
				t.Errorf("%s accepted %q", name, v)
			}
		}
		if len(r.calls) != 0 {
			t.Errorf("%q reached the runner: %v", v, r.calls)
		}
	}
	for _, v := range []string{"/data", "data", "./-x", "/data/-x", "pv_a-1", "42", "a-"} {
		if err := validateQuotaArg("path", v); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
}
