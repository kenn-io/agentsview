package db

import (
	"encoding/json"
	"fmt"
	"os"
)

// ProjectIdentityFileVersion is the format version of ProjectIdentityFile.
const ProjectIdentityFileVersion = 1

// ProjectIdentityFile is the identity export one machine writes for its own
// sessions with 'agentsview project identities'. Another machine that
// receives that machine's session files reads it through a filesystem
// session source, because the copied transcripts alone cannot show which
// repository a session's directory belonged to.
type ProjectIdentityFile struct {
	Version    int                           `json:"version"`
	DatabaseID string                        `json:"database_id,omitempty"`
	Revision   int64                         `json:"revision"`
	Sessions   []RemoteOriginSessionIdentity `json:"sessions"`
}

// ReadProjectIdentityFile reads and validates an identity export.
func ReadProjectIdentityFile(path string) (ProjectIdentityFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return ProjectIdentityFile{}, fmt.Errorf("opening identities file: %w", err)
	}
	defer func() { _ = f.Close() }()
	var file ProjectIdentityFile
	if err := json.NewDecoder(f).Decode(&file); err != nil {
		return ProjectIdentityFile{}, fmt.Errorf("decoding identities file %s: %w", path, err)
	}
	if file.Version != ProjectIdentityFileVersion {
		return ProjectIdentityFile{}, fmt.Errorf(
			"identities file %s has version %d; this release reads version %d",
			path, file.Version, ProjectIdentityFileVersion,
		)
	}
	return file, nil
}
