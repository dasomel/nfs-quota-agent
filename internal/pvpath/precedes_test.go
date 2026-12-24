package pvpath

import "testing"

func TestPrecedes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		aGuess        bool
		a             string
		bGuess        bool
		b             string
		want, reverse bool
	}{
		{"direct before guess", false, "z", true, "a", true, false},
		{"then name", false, "a", false, "b", true, false},
		{"name among guesses", true, "a", true, "b", true, false},
		{"equal", false, "a", false, "a", false, false},
	} {
		if got := Precedes(tc.aGuess, tc.a, tc.bGuess, tc.b); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
		if got := Precedes(tc.bGuess, tc.b, tc.aGuess, tc.a); got != tc.reverse {
			t.Errorf("%s reversed: %v, want %v", tc.name, got, tc.reverse)
		}
	}
}
