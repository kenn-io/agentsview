package rebuilddb

import (
	"go.kenn.io/agentsview/internal/db/artifactdb"
)

func smallArtifactExportLoadLimits() artifactdb.ArtifactExportLoadLimits {
	return artifactdb.ArtifactExportLoadLimits{
		Messages: 2, UsageEvents: 2,
		MessageToolCalls: 2, ToolResultEvents: 2,
		SessionToolCalls: 3, SessionResultEvents: 3,
		MessageBytes: 1 << 20, UsageBytes: 1 << 20,
	}
}
