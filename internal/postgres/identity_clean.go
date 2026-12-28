package postgres

import (
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/export"
)

// All identities of a push go in one transaction, so one value that PostgreSQL
// cannot store would stop the push of every session. An identity whose key or
// repository path has such a value stays local, and so does its delete: a
// changed value could name another folder, repository, or session. Other values
// are cleaned.
func storablePGIdentities(identities []export.ProjectIdentityObservation) []export.ProjectIdentityObservation {
	identities = slices.DeleteFunc(slices.Clone(identities), func(obs export.ProjectIdentityObservation) bool {
		return !storablePGText(obs.SessionID, obs.Project, obs.Machine, obs.RootPath, obs.GitRemote,
			obs.RepositoryPath, obs.WorktreeRootPath)
	})
	for i := range identities {
		obs := &identities[i]
		for _, field := range []*string{
			&obs.GitRemoteName, &obs.WorktreeName, &obs.GitBranch,
			&obs.NormalizedRemote, &obs.KeySource, &obs.Key,
		} {
			// PostgreSQL can store a control character in a path, so it stays.
			if !storablePGText(*field) {
				*field = sanitizePG(*field)
			}
		}
		obs.WorktreeRelationship = export.WorktreeRelationship(sanitizePG(string(obs.WorktreeRelationship)))
		obs.CheckoutState = export.CheckoutState(sanitizePG(string(obs.CheckoutState)))
		obs.RemoteResolution = export.ProjectResolution(sanitizePG(string(obs.RemoteResolution)))
		obs.RemoteCandidateCount = min(max(obs.RemoteCandidateCount, 0), math.MaxInt32)
	}
	return identities
}

func preparePGIdentityDeletes(delta *projectdb.ProjectIdentityPublicationDelta) {
	// An identity that can no longer be stored must not leave its old row behind.
	for _, obs := range delta.Snapshots {
		if len(storablePGIdentities([]export.ProjectIdentityObservation{obs})) == 0 {
			delta.SnapshotDeletes = append(delta.SnapshotDeletes,
				projectdb.SessionProjectIdentitySnapshotKey{SessionID: obs.SessionID, Project: obs.Project})
		}
	}
	for _, obs := range delta.Observations {
		if len(storablePGIdentities([]export.ProjectIdentityObservation{obs})) == 0 {
			delta.ObservationDeletes = append(delta.ObservationDeletes, projectdb.ProjectIdentityObservationKey{
				Project: obs.Project, Machine: obs.Machine, RootPath: obs.RootPath, GitRemote: obs.GitRemote,
			})
		}
	}
	delta.ObservationDeletes = slices.DeleteFunc(delta.ObservationDeletes, func(key projectdb.ProjectIdentityObservationKey) bool {
		return !storablePGText(key.Project, key.Machine, key.RootPath, key.GitRemote)
	})
	delta.SnapshotDeletes = slices.DeleteFunc(delta.SnapshotDeletes, func(key projectdb.SessionProjectIdentitySnapshotKey) bool {
		return !storablePGText(key.SessionID, key.Project)
	})
}

func storablePGText(values ...string) bool {
	return !slices.ContainsFunc(values, func(v string) bool {
		return !utf8.ValidString(v) || strings.ContainsRune(v, 0)
	})
}
