package db

import "go.kenn.io/agentsview/internal/parser"

// ApplyParsedSessionIdentity copies parser-owned session identity and pull
// request links onto a DB session.
func ApplyParsedSessionIdentity(dst *Session, src parser.ParsedSession) {
	dst.Agent = string(src.Agent)
	dst.AgentLabel = src.AgentLabel
	dst.Entrypoint = src.Entrypoint
	dst.SessionKind = src.SessionKind
	dst.RecordedProject = src.RecordedProject
	dst.PRLinks = src.PRLinks
	dst.ForkedFromSessionID = src.ForkedFromSessionID
}
