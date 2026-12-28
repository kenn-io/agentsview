package coretest

import (
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

func ArtifactImportTestWork(origin string, sequence int) db.ArtifactImportWork {
	return db.ArtifactImportWork{
		Origin: origin,
		Kind:   "checkpoints",
		Name:   fmt.Sprintf("cp-%010d.json", sequence),
		SHA256: strings.Repeat("a", 64),
		Size:   42,
	}
}
