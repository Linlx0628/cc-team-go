package version

var (
	// Version is the release version, injected at build time.
	Version = "0.1.0-dev"
	// Commit is the git commit, injected at build time.
	Commit = "unknown"
	// BuildDate is the UTC build time, injected at build time.
	BuildDate = "unknown"
)

// String returns a human-readable build identifier.
func String() string {
	return Version + " (" + Commit + ", " + BuildDate + ")"
}
