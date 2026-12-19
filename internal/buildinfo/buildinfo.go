// Package buildinfo holds the version and commit, set at build time with
// -ldflags "-X github.com/ralph/fibre-recorder/internal/buildinfo.Version=... -X github.com/ralph/fibre-recorder/internal/buildinfo.Commit=...".
package buildinfo

var (
	Version = "dev"
	Commit  = "none"
)

// String is the one-line version shown by `fibre-recorder version`.
func String() string {
	return "fibre-recorder " + Version + " (" + Commit + ")"
}
