package coretest

import (
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func BranchBatchWrite(id, agent, cwd, sessBranch string, obs export.ProjectIdentityObservation) db.SessionBatchWrite {
	return db.SessionBatchWrite{
		Session: db.Session{
			ID: id, Project: "demo", Machine: "local", Agent: agent, Cwd: cwd, GitBranch: sessBranch,
		},
		IdentityObservation: obs,
	}
}

func BranchTestObs(
	id, root, remote string,
	state export.CheckoutState,
	branch string,
	at time.Time,
) export.ProjectIdentityObservation {
	res := export.ProjectResolutionResolved
	if state == export.CheckoutUnknown && remote == "" {
		res = export.ProjectResolutionUnknown
	}
	obs := export.ProjectIdentityObservation{
		SessionID:        id,
		Project:          "demo",
		Machine:          "local",
		RootPath:         root,
		RepositoryPath:   "/repos/demo",
		WorktreeRootPath: root,
		RemoteResolution: res,
		CheckoutState:    state,
		GitBranch:        branch,
		ObservedAt:       at,
	}
	if remote != "" {
		obs.GitRemoteName = "origin"
		obs.GitRemote = remote
	}
	return obs
}
