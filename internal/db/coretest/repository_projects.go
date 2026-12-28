package coretest

import (
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func RepositorySession(id, project, remote string) (db.Session, export.ProjectIdentityObservation) {
	s := db.Session{ID: id, Project: project, Machine: "remote", Agent: "codex", Cwd: "/workspace/" + project}
	obs := export.WithRecordedGitRemote(export.ProjectIdentityObservation{
		SessionID: id, Project: project, Machine: s.Machine, RootPath: s.Cwd,
		ObservedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}, remote)
	return s, obs
}
