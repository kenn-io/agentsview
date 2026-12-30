// Package conversationdb exports conversations from the SQLite archive as a
// stream of changes, and removes the records of deleted messages from it.
package conversationdb

import "go.kenn.io/agentsview/internal/db"

// Conversation holds the conversation queries of an open archive.
type Conversation struct {
	*db.DB
}

// New returns the conversation queries of core.
func New(core *db.DB) *Conversation { return &Conversation{DB: core} }
