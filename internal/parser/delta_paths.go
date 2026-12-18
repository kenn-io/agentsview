package parser

// deltaDefaultDirs returns platform-specific default Delta data directories.
// Each root holds the unified conversation store (data.sqlite).
func deltaDefaultDirs() []string {
	return []string{
		// macOS
		"Library/Application Support/delta",
		// Linux
		".local/share/delta",
		// Windows
		"AppData/Local/delta",
	}
}
