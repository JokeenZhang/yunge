package buildinfo

// Version and Commit are injected at build time via -ldflags -X.
var (
	Version = "dev"
	Commit  = "none"
)
