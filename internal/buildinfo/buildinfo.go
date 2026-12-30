// Package buildinfo holds the version of the running program. The main package
// copies the values that the linker set into it at startup.
package buildinfo

var (
	Version   = "dev"
	Commit    = "unknown"
	BuildDate = ""
	// Distribution names who ships this binary, set at link time: a package
	// manager such as "homebrew", or "kenn" for official direct downloads.
	// Empty for source builds.
	Distribution = ""
)
