package projectdb

import (
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

// ProjectIdentityFileVersion is the format version of ProjectIdentityFile.
const ProjectIdentityFileVersion = 1

// ProjectIdentityFile is the identity export one machine writes for its own
// sessions with 'agentsview project identities'. Another machine that
// receives that machine's session files reads it through a filesystem
// session source, because the copied transcripts alone cannot show which
// repository a session's directory belonged to.
type ProjectIdentityFile struct {
	Version    int                              `json:"version"`
	DatabaseID string                           `json:"database_id,omitempty"`
	Revision   int64                            `json:"revision"`
	Sessions   []db.RemoteOriginSessionIdentity `json:"sessions"`
}

// ParseProjectIdentityFile decodes and validates an identity export.
func ParseProjectIdentityFile(data []byte) (ProjectIdentityFile, error) {
	var file ProjectIdentityFile
	if err := json.Unmarshal(data, &file); err != nil {
		return ProjectIdentityFile{}, fmt.Errorf("decoding identities file: %w", err)
	}
	if file.Version != ProjectIdentityFileVersion {
		return ProjectIdentityFile{}, fmt.Errorf(
			"identities file has version %d; this release reads version %d",
			file.Version, ProjectIdentityFileVersion,
		)
	}
	return file, nil
}
