package parser

import "runtime"

// coworkDefaultDirs returns the default directories that hold Claude
// Desktop "cowork" (local agent mode) session data on this platform.
func coworkDefaultDirs() []string {
	return coworkDefaultDirsFor(runtime.GOOS)
}

// coworkDefaultDirsFor returns the cowork default directories for goos. The
// Claude desktop app is an Electron app, so its user-data directory follows
// the standard Electron convention per platform:
//
//	macOS:   ~/Library/Application Support/Claude
//	Linux:   ~/.config/Claude
//	Windows: %LOCALAPPDATA%\Packages\Claude_pzs8sxrjxfjjc\LocalCache\Roaming\Claude
//	         or %APPDATA%\Claude on non-MSIX/older installs
//
// Cowork sessions live under <userData>/local-agent-mode-sessions. Other
// Unix systems use the Linux layout. In Docker the host directory is
// mounted and COWORK_DIR points at the mount.
func coworkDefaultDirsFor(goos string) []string {
	switch goos {
	case "darwin":
		return []string{"Library/Application Support/Claude/local-agent-mode-sessions"}
	case "windows":
		return []string{
			// MSIX package install
			"AppData/Local/Packages/Claude_pzs8sxrjxfjjc/" +
				"LocalCache/Roaming/Claude/local-agent-mode-sessions",
			// Non-MSIX / older installs
			"AppData/Roaming/Claude/local-agent-mode-sessions",
		}
	default:
		return []string{".config/Claude/local-agent-mode-sessions"}
	}
}
