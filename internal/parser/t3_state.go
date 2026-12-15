package parser

import (
	"context"
	"strings"
)

// T3SessionID maps a T3 Code provider driver and native thread ID to the
// stored session ID, or false for an unknown driver or a malformed ID. ctx
// bounds the Pi header read.
func T3SessionID(ctx context.Context, driver, nativeID string) (string, bool) {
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
	case "kiro":
		agent = AgentKiro
	default:
		return "", false
	}
	def, ok := AgentByType(agent)
	if !ok {
		return "", false
	}
	if agent == AgentPi {
		// T3 names a Pi thread by its session file; the stored ID is the
		// file header's id, else the file stem, as pi.go derives it.
		nativeID = piHeaderLookup(func(p string) (string, bool) {
			return piSessionHeader(ctx, p)
		}).transcriptID(nativeID, false)
	}
	switch agent {
	case AgentOpenCode, AgentPi, AgentMuse, AgentKiro:
		if !evenerSafeID(nativeID) {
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
