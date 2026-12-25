package agent

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// Unknown limits are logged when the state changes, not on every sample.
func TestUnknownLimitsAreLoggedOncePerChange(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	f := newUsageEventFixture()
	failed := func() *status.UsageSample {
		return &status.UsageSample{ReportFailed: true, ReportError: errors.New("report-broke")}
	}
	count := func() [2]int {
		return [2]int{strings.Count(logs.String(), "Quota limits are unknown"), strings.Count(logs.String(), "Quota limits can be read again")}
	}
	for i, step := range []struct {
		sample *status.UsageSample
		want   [2]int
	}{
		{&status.UsageSample{}, [2]int{0, 0}},
		{failed(), [2]int{1, 0}},
		{failed(), [2]int{1, 0}},
		{&status.UsageSample{}, [2]int{1, 1}},
		{&status.UsageSample{}, [2]int{1, 1}},
		{failed(), [2]int{2, 1}},
	} {
		f.a.publishUsageSample(step.sample)
		if got := count(); got != step.want {
			t.Errorf("step %d: warned, recovered = %v, want %v", i, got, step.want)
		}
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "report-broke") {
		t.Errorf("no warning with the cause:\n%s", logs.String())
	}
}
