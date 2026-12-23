package postgres

import (
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

// All identities of a push go in one transaction, so one value that PostgreSQL
// cannot store would stop the push of every session. An identity whose key has
// such a value stays local, and so does its delete: changing the key could give
// it the key of another folder or session. Other values are cleaned.
func storablePGIdentities(identities []export.ProjectIdentityObservation) []export.ProjectIdentityObservation {
	identities = slices.DeleteFunc(slices.Clone(identities), func(obs export.ProjectIdentityObservation) bool {
		return !storablePGText(obs.SessionID, obs.Project, obs.Machine, obs.RootPath, obs.GitRemote)
	})
	for i := range identities {
		obs := &identities[i]
		for _, field := range []*string{
			&obs.GitRemoteName, &obs.RepositoryPath, &obs.WorktreeName, &obs.WorktreeRootPath, &obs.GitBranch,
			&obs.NormalizedRemote, &obs.KeySource, &obs.Key,
		} {
			*field = sanitizePG(*field)
		}
		obs.WorktreeRelationship = export.WorktreeRelationship(sanitizePG(string(obs.WorktreeRelationship)))
		obs.CheckoutState = export.CheckoutState(sanitizePG(string(obs.CheckoutState)))
		obs.RemoteResolution = export.ProjectResolution(sanitizePG(string(obs.RemoteResolution)))
		obs.RemoteCandidateCount = min(max(obs.RemoteCandidateCount, 0), math.MaxInt32)
	}
	return identities
}

func dropUnstorablePGDeletes(delta *db.ProjectIdentityPublicationDelta) {
	delta.ObservationDeletes = slices.DeleteFunc(delta.ObservationDeletes, func(key db.ProjectIdentityObservationKey) bool {
		return !storablePGText(key.Project, key.Machine, key.RootPath, key.GitRemote)
	})
	delta.SnapshotDeletes = slices.DeleteFunc(delta.SnapshotDeletes, func(key db.SessionProjectIdentitySnapshotKey) bool {
		return !storablePGText(key.SessionID, key.Project)
	})
}

func storablePGText(values ...string) bool {
	return !slices.ContainsFunc(values, func(v string) bool {
		return !utf8.ValidString(v) || strings.ContainsRune(v, 0)
	})
}
