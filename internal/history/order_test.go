package history

import (
	"fmt"
	"testing"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// The dashboard reloads the trends on a timer; equal usage must not reshuffle.
func TestGetAllTrendsOrdersEqualUsageByPath(t *testing.T) {
	s, err := NewStore(t.TempDir()+"/history.json", time.Minute, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var usages []status.DirUsage
	for i := range 20 {
		usages = append(usages, status.DirUsage{Path: fmt.Sprintf("/x/%02d", i), Used: 7})
	}
	if err := s.Record(usages); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		for i, trend := range s.GetAllTrends() {
			if trend.Path != usages[i].Path {
				t.Fatalf("position %d = %s, want %s", i, trend.Path, usages[i].Path)
			}
		}
	}
}
