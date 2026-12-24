package pvpath

import "testing"

func TestPrecedes(t *testing.T) {
	type pv struct {
		bound, guess bool
		name         string
	}
	for _, tc := range []struct {
		name          string
		a, b          pv
		want, reverse bool
	}{
		{"bound before released", pv{true, false, "z"}, pv{false, false, "a"}, true, false},
		{"bound guess before released direct", pv{true, true, "z"}, pv{false, false, "a"}, true, false},
		{"direct before guess", pv{true, false, "z"}, pv{true, true, "a"}, true, false},
		{"then name", pv{true, false, "a"}, pv{true, false, "b"}, true, false},
		{"name among guesses", pv{false, true, "a"}, pv{false, true, "b"}, true, false},
		{"equal", pv{true, false, "a"}, pv{true, false, "a"}, false, false},
	} {
		if got := Precedes(tc.a.bound, tc.a.guess, tc.a.name, tc.b.bound, tc.b.guess, tc.b.name); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
		if got := Precedes(tc.b.bound, tc.b.guess, tc.b.name, tc.a.bound, tc.a.guess, tc.a.name); got != tc.reverse {
			t.Errorf("%s reversed: %v, want %v", tc.name, got, tc.reverse)
		}
	}
}
