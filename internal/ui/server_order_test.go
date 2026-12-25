package ui

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// Rows with equal usage keep one order, whatever order they were found in.
func TestSortDirUsagesIsTotal(t *testing.T) {
	want := []string{"/x/full", "/x/half-a", "/x/half-b", "/x/big", "/x/none-a", "/x/none-b"}
	usages := []status.DirUsage{
		{Path: "/x/full", Used: 9, Quota: 10, QuotaPct: 90},
		{Path: "/x/half-a", Used: 1, Quota: 2, QuotaPct: 50},
		{Path: "/x/half-b", Used: 100, Quota: 200, QuotaPct: 50},
		{Path: "/x/big", Used: 500},
		{Path: "/x/none-a", Used: 5},
		{Path: "/x/none-b", Used: 5},
	}
	for range 200 {
		// #nosec G404 -- shuffling test input
		rand.Shuffle(len(usages), func(i, j int) { usages[i], usages[j] = usages[j], usages[i] })
		sortDirUsages(usages)
		var got []string
		for _, du := range usages {
			got = append(got, du.Path)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}
