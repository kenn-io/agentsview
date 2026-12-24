package parser

// AntigravitySummariesDBName is the per-root store where Antigravity keeps
// conversation titles, apart from each conversation's transcript.
const AntigravitySummariesDBName = "conversation_summaries.db"

// CrushDBName is the SQLite store filename inside each project's
// <project>/.crush data directory.
const CrushDBName = "crush.db"

type gooseRowScanner interface {
	Scan(...any) error
}

// GooseDBName is the SQLite filename inside Goose's sessions directory.
const GooseDBName = "sessions.db"
