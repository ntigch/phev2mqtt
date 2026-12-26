package cmd

import "testing"

func TestVersionString(t *testing.T) {
	for in, want := range map[string]string{"": "unknown", "(devel)": "unknown", "v1.13.0": "v1.13.0"} {
		if got := versionString(in); got != want {
			t.Errorf("versionString(%q) = %q, want %q", in, got, want)
		}
	}
	if rootCmd.Version == "" {
		t.Error("--version is not set")
	}
}
