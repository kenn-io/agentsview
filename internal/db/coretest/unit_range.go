package coretest

import "go.kenn.io/agentsview/internal/db"

// AsSystem marks a corpus message as is_system.
func AsSystem(m db.Message) db.Message {
	m.IsSystem = true
	return m
}
