// Package artifactdb exchanges sessions with other machines through artifacts.
// It publishes, exports and imports them, and keeps their checkpoints in the
// SQLite archive.
package artifactdb

import "go.kenn.io/agentsview/internal/db"

// Artifact holds the artifact exchange operations of an open archive.
type Artifact struct {
	*db.DB
}

// New returns the artifact exchange operations of core.
func New(core *db.DB) *Artifact { return &Artifact{DB: core} }
