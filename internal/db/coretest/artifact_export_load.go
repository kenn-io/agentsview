package coretest

import "go.kenn.io/agentsview/internal/db"

func SmallArtifactExportLoadLimits() db.ArtifactExportLoadLimits {
	return db.ArtifactExportLoadLimits{
		Messages: 2, UsageEvents: 2,
		MessageToolCalls: 2, ToolResultEvents: 2,
		SessionToolCalls: 3, SessionResultEvents: 3,
		MessageBytes: 1 << 20, UsageBytes: 1 << 20,
	}
}
