package parser

import (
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
	default:
		return "", false
	}
	def, ok := AgentByType(agent)
	if !ok {
		return "", false
	}
	if agent == AgentOpenCode {
		if !openCodeNativeID.MatchString(nativeID) {
			return "", false
		}
	} else if !launchedValidID.MatchString(nativeID) {
		return "", false
	}
	if agent == AgentCodex {
		nativeID = strings.ToLower(nativeID)
	}
	return def.IDPrefix + nativeID, true
}
