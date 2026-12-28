package rebuilddb

import (
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db/artifactdb"
)

func artifactImportTestWork(origin string, sequence int) artifactdb.ArtifactImportWork {
	return artifactdb.ArtifactImportWork{
		Origin: origin,
		Kind:   "checkpoints",
		Name:   fmt.Sprintf("cp-%010d.json", sequence),
		SHA256: strings.Repeat("a", 64),
		Size:   42,
	}
}
