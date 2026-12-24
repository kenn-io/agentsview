package parser

import (
	"path/filepath"
	"strings"
)

// codebuddyDefaultDirs returns platform-specific default directories holding
// CodeBuddyExtension data.
func codebuddyDefaultDirs() []string {
	return []string{
		// Windows
		"AppData/Local/CodeBuddyExtension/Data",
		// macOS
		"Library/Application Support/CodeBuddyExtension/Data",
		// Linux (4.x extension uses .local/share; .config kept for older configs)
		".local/share/CodeBuddyExtension/Data",
		".config/CodeBuddyExtension/Data",
		// CodeBuddy CLI and IDE 5.x
		".codebuddy/projects",
	}
}

// cursorIDEDefaultDirs returns platform-specific default directories holding
// state.vscdb.
func cursorIDEDefaultDirs() []string {
	return []string{
		// macOS
		"Library/Application Support/Cursor/User/globalStorage",
		// Linux
		".config/Cursor/User/globalStorage",
		// Windows
		"AppData/Roaming/Cursor/User/globalStorage",
	}
}

// ResolveGoosePathRoot expands GOOSE_PATH_ROOT using Goose's producer-defined
// data layout. Unlike goose_dirs, the environment variable is never a direct
// sessions directory, even when its basename is "data" or "sessions".
func ResolveGoosePathRoot(root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	return filepath.Join(root, "data", "sessions")
}

// kiloLegacyDefaultDirs returns the platform-specific default
// directories for Kilo (legacy) session storage. VSCode canonicalizes
// the on-disk extension directory name to all lowercase, so use
// "kilocode.kilo-code" even when the marketplace ID is mixed-case.
//
// Windows users with multiple VSCode variants typically have
// Code/User, Code - Insiders/User, and VSCodium/User; kilo IDE
// normally runs in the standard Code variant. Add the other
// variants here if need arises.
func kiloLegacyDefaultDirs() []string {
	return []string{
		// macOS
		"Library/Application Support/Code/User/globalStorage/kilocode.kilo-code",
		// Linux
		".config/Code/User/globalStorage/kilocode.kilo-code",
		// Windows
		"AppData/Roaming/Code/User/globalStorage/kilocode.kilo-code",
	}
}

// kiroIDEDefaultDirs returns the platform-specific default
// directories for Kiro IDE session storage.
func kiroIDEDefaultDirs() []string {
	return []string{
		// macOS
		"Library/Application Support/Kiro/User/globalStorage/kiro.kiroagent",
		// Windows
		"AppData/Roaming/Kiro/User/globalStorage/kiro.kiroagent",
		// Linux
		".config/Kiro/User/globalStorage/kiro.kiroagent",
	}
}
