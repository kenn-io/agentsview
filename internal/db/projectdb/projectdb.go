// Package projectdb names and maps the projects of the SQLite archive. It keeps
// worktree mapping rules, project identities, and the project that a person
// assigned to a session.
package projectdb

import "go.kenn.io/agentsview/internal/db"

// Project holds the project queries of an open archive.
type Project struct {
	*db.DB
}

// New returns the project queries of core.
func New(core *db.DB) *Project { return &Project{DB: core} }
