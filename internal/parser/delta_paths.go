package parser

// deltaDefaultDirs returns platform-specific default Delta data directories.
// Each root holds the current-account marker and one per-account store
// directory (user_<id>/data.sqlite).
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
