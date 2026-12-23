package postgres

import (
	"math"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

// All identities of a push go in one transaction, so one value that PostgreSQL
// cannot store would stop the push of every session. The local archive keeps the
// exact values: they name folders and sessions there.
func cleanPGIdentity(obs export.ProjectIdentityObservation) export.ProjectIdentityObservation {
	for _, field := range []*string{
		&obs.SessionID, &obs.Project, &obs.Machine, &obs.RootPath, &obs.GitRemote, &obs.GitRemoteName,
		&obs.RepositoryPath, &obs.WorktreeName, &obs.WorktreeRootPath, &obs.GitBranch,
		&obs.NormalizedRemote, &obs.KeySource, &obs.Key,
	} {
		*field = sanitizePG(*field)
	}
	obs.WorktreeRelationship = export.WorktreeRelationship(sanitizePG(string(obs.WorktreeRelationship)))
	obs.CheckoutState = export.CheckoutState(sanitizePG(string(obs.CheckoutState)))
	obs.RemoteResolution = export.ProjectResolution(sanitizePG(string(obs.RemoteResolution)))
	obs.RemoteCandidateCount = min(max(obs.RemoteCandidateCount, 0), math.MaxInt32)
	return obs
}

func cleanPGIdentityDeletes(delta *db.ProjectIdentityPublicationDelta) {
	for i := range delta.ObservationDeletes {
		key := &delta.ObservationDeletes[i]
		key.Project, key.Machine = sanitizePG(key.Project), sanitizePG(key.Machine)
		key.RootPath, key.GitRemote = sanitizePG(key.RootPath), sanitizePG(key.GitRemote)
	}
	for i := range delta.SnapshotDeletes {
		key := &delta.SnapshotDeletes[i]
		key.SessionID, key.Project = sanitizePG(key.SessionID), sanitizePG(key.Project)
	}
}

// distinctPGIdentities keeps the last of the observations that cleaning gave the
// same key. An upsert of several rows fails when two of them have the same key.
func distinctPGIdentities(observations []export.ProjectIdentityObservation) []export.ProjectIdentityObservation {
	keyOf := func(obs export.ProjectIdentityObservation) db.ProjectIdentityObservationKey {
		return db.ProjectIdentityObservationKey{
			Project: obs.Project, Machine: obs.Machine, RootPath: obs.RootPath, GitRemote: obs.GitRemote,
		}
	}
	last := make(map[db.ProjectIdentityObservationKey]int, len(observations))
	for i, obs := range observations {
		last[keyOf(obs)] = i
	}
	if len(last) == len(observations) {
		return observations
	}
	i := -1
	return slices.DeleteFunc(observations, func(obs export.ProjectIdentityObservation) bool {
		i++
		return last[keyOf(obs)] != i
	})
}
