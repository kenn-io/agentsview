package parser

import (
	"path/filepath"
	"strings"
)

// VirtualSourcePath identifies one logical source inside a shared physical
// container path, for example one conversation row inside a SQLite database.
func VirtualSourcePath(containerPath, sourceID string) string {
	return containerPath + "#" + sourceID
}

// ParseVirtualSourcePath splits a path created by VirtualSourcePath.
func ParseVirtualSourcePath(path string) (string, string, bool) {
	containerPath, sourceID, ok := strings.CutLast(path, "#")
	if !ok {
		return "", "", false
	}
	if containerPath == "" || sourceID == "" {
		return "", "", false
	}
	return containerPath, sourceID, true
}

// ParseVirtualSourcePathForBase splits a virtual source path and verifies that
// the physical container has the expected base filename.
func ParseVirtualSourcePathForBase(
	path string,
	baseName string,
) (string, string, bool) {
	containerPath, sourceID, ok := ParseVirtualSourcePath(path)
	if !ok || filepath.Base(containerPath) != baseName {
		return "", "", false
	}
	return containerPath, sourceID, true
}

// SourcePhysicalPath resolves a provider's virtual member without opening it.
func SourcePhysicalPath(agent AgentType, path string) string {
	var container string
	var ok bool
	switch agent {
	case AgentOpenCode, AgentKilo, AgentMiMoCode, AgentIcodemate:
		container, _, ok = parseOpenCodeFormatVirtualPath(openCodeProviderSpecForAgent(agent).dbName, path)
	case AgentKiro:
		container, _, ok = kiroSQLiteVirtualPathParts(path)
	case AgentZed:
		container, _, ok = parseZedVirtualPath(path)
	case AgentShelley:
		container, _, ok = parseShelleyVirtualPath(path)
	case AgentCursorIDE:
		container, _, ok = parseCursorIDEVirtualPath(path)
	case AgentTrae:
		container, _, ok = splitTraeVirtualPath(path)
	case AgentWindsurf:
		container, _, ok = SplitWindsurfVirtualPath(path)
	case AgentVSCopilot:
		container, _, ok = splitVisualStudioCopilotVirtualPath(path)
	case AgentAider:
		container, _, ok = ParseAiderVirtualPath(path)
	case AgentOpenClaw:
		container, _, ok = openClawSQLiteParseVirtualPath(path)
	case AgentOmnigent:
		container, _, ok = parseOmnigentVirtualPath(path)
	case AgentDevin:
		container, _, ok = ParseVirtualSourcePathForBase(path, devinDBFilename)
	case AgentHermes, AgentAugureDesktop:
		container, _, ok = ParseVirtualSourcePathForBase(path, "state.db")
	case AgentGoose:
		container, _, ok = ParseVirtualSourcePathForBase(path, GooseDBName)
	case AgentCrush:
		container, _, ok = ParseVirtualSourcePathForBase(path, CrushDBName)
	case AgentForge:
		container, _, ok = ParseVirtualSourcePathForBase(path, ForgeDBFilename)
	case AgentPiebald:
		container, _, ok = ParseVirtualSourcePathForBase(path, PiebaldDBFilename)
	case AgentWarp:
		container, _, ok = ParseVirtualSourcePathForBase(path, WarpDBFilename)
	case AgentZCode:
		container, _, ok = ParseVirtualSourcePathForBase(path, ZCodeDBName)
	default:
		return path
	}
	if ok {
		return container
	}
	return path
}
