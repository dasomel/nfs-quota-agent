package main

import (
	"os"
	"testing"
)

func TestUIAuthToken(t *testing.T) {
	for _, tc := range []struct {
		name  string
		unset bool
		value string
		want  string
	}{
		{name: "unset", unset: true, want: ""},
		{name: "set", value: "s3cret", want: "s3cret"},
		{name: "trailing newline", value: "  s3cret\n", want: "s3cret"},
		{name: "whitespace only", value: " \t\n", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Setenv first so the original value is restored after Unsetenv.
			t.Setenv("NFS_QUOTA_UI_AUTH_TOKEN", tc.value)
			if tc.unset {
				if err := os.Unsetenv("NFS_QUOTA_UI_AUTH_TOKEN"); err != nil {
					t.Fatal(err)
				}
			}
			if got := uiAuthToken(); got != tc.want {
				t.Errorf("uiAuthToken() = %q, want %q", got, tc.want)
			}
		})
	}
}
