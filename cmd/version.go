package cmd

import "runtime/debug"

// version returns the version Go stamped into the binary: the git tag it was
// built from, or a pseudo-version with the commit between releases. It is
// "unknown" when built without git information.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	return versionString(info.Main.Version)
}

func versionString(v string) string {
	if v == "" || v == "(devel)" {
		return "unknown"
	}
	return v
}
