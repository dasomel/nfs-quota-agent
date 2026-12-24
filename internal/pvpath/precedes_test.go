package pvpath

import (
	"testing"

	v1 "k8s.io/api/core/v1"
)

func TestPrecedes(t *testing.T) {
	type pv struct {
		phase v1.PersistentVolumePhase
		guess bool
		name  string
	}
	const bound, released, available = v1.VolumeBound, v1.VolumeReleased, v1.VolumeAvailable
	for _, tc := range []struct {
		name          string
		a, b          pv
		want, reverse bool
	}{
		{"bound before released", pv{bound, false, "z"}, pv{released, false, "a"}, true, false},
		{"bound guess before released direct", pv{bound, true, "z"}, pv{released, false, "a"}, true, false},
		{"released before available", pv{released, false, "z"}, pv{available, false, "a"}, true, false},
		{"released before failed", pv{released, false, "z"}, pv{v1.VolumeFailed, false, "a"}, true, false},
		{"released guess before available direct", pv{released, true, "z"}, pv{available, false, "a"}, true, false},
		{"other phases tie, by name", pv{v1.VolumePending, false, "a"}, pv{available, false, "b"}, true, false},
		{"direct before guess", pv{bound, false, "z"}, pv{bound, true, "a"}, true, false},
		{"then name", pv{bound, false, "a"}, pv{bound, false, "b"}, true, false},
		{"name among guesses", pv{released, true, "a"}, pv{released, true, "b"}, true, false},
		{"equal", pv{bound, false, "a"}, pv{bound, false, "a"}, false, false},
	} {
		if got := Precedes(tc.a.phase, tc.a.guess, tc.a.name, tc.b.phase, tc.b.guess, tc.b.name); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
		if got := Precedes(tc.b.phase, tc.b.guess, tc.b.name, tc.a.phase, tc.a.guess, tc.a.name); got != tc.reverse {
			t.Errorf("%s reversed: %v, want %v", tc.name, got, tc.reverse)
		}
	}
}
