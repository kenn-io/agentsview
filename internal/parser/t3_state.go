package parser

import (
	"path/filepath"
	"regexp"
	"strings"
)

// openCodeNativeID matches OpenCode session IDs, which are case-sensitive.
var openCodeNativeID = regexp.MustCompile(`^ses_[A-Za-z0-9_-]+$`)

// T3SessionID maps a T3 Code provider driver and native thread ID to the
// stored session ID, or false for an unknown driver or a malformed ID.
func T3SessionID(driver, nativeID string) (string, bool) {
	var agent AgentType
	switch driver {
	case "claudeAgent":
		agent = AgentClaude
	case "codex":
		agent = AgentCodex
	case "antigravity":
		agent = AgentAntigravityCLI
	case "opencode":
		agent = AgentOpenCode
	case "pi":
		agent = AgentPi
	case "cursor":
		agent = AgentCursor
	case "grok":
		agent = AgentGrok
	case "muse":
		agent = AgentMuse
	default:
		return "", false
	}
	def, ok := AgentByType(agent)
	if !ok {
		return "", false
	}
	switch agent {
	case AgentOpenCode:
		if !openCodeNativeID.MatchString(nativeID) {
			return "", false
		}
	case AgentPi:
		// T3 names a Pi thread by its session file; the stored ID is the
		// file header's id, else the file stem, as pi.go derives it.
		header, ok := piSessionHeaderID(nativeID)
		if !ok {
			return "", false
		}
		if header == "" {
			header = strings.TrimSuffix(filepath.Base(nativeID), ".jsonl")
		}
		nativeID = header
		if !t3SafeName(nativeID) {
			return "", false
		}
	case AgentMuse:
		if !t3SafeName(nativeID) {
			return "", false
		}
	default:
		if !launchedValidID.MatchString(nativeID) {
			return "", false
		}
	}
	if agent == AgentCodex {
		nativeID = strings.ToLower(nativeID)
	}
	return def.IDPrefix + nativeID, true
}

func t3SafeName(s string) bool {
	return s != "" && !strings.ContainsAny(s, "\\/:\x00") && isSafeSinglePathComponent(s)
}
