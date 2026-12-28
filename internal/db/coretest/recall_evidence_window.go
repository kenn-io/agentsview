package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func InsertVerifiedRecallSelection(
	t *testing.T,
	d *db.DB,
	recallID string,
	sessionID string,
	start int,
	end int,
	toolUseIDs []string,
) db.RecallEvidenceSelectionMetadata {
	t.Helper()

	window, err := d.BuildRecallEvidenceWindow(
		t.Context(), sessionID, start, end,
	)
	require.NoError(t, err)
	metadata, err := window.BindSelection(db.RecallEvidenceSelection{
		MessageStartOrdinal: start,
		MessageEndOrdinal:   end,
		ToolUseIDs:          toolUseIDs,
	})
	require.NoError(t, err)
	evidence := make([]db.RecallEvidence, 0, max(1, len(metadata.ToolUseIDs)))
	if len(metadata.ToolUseIDs) == 0 {
		evidence = append(evidence, db.RecallEvidence{})
	} else {
		for _, toolUseID := range metadata.ToolUseIDs {
			evidence = append(evidence, db.RecallEvidence{ToolUseID: toolUseID})
		}
	}
	for i := range evidence {
		evidence[i].SessionID = sessionID
		evidence[i].MessageStartOrdinal = start
		evidence[i].MessageEndOrdinal = end
		evidence[i].MessageStartSourceUUID = metadata.MessageStartSourceUUID
		evidence[i].MessageEndSourceUUID = metadata.MessageEndSourceUUID
		evidence[i].ContentDigest = metadata.ContentDigest
	}
	_, err = d.InsertRecallEntry(t.Context(), db.RecallEntry{
		ID:              recallID,
		Type:            "fact",
		Scope:           "project",
		Status:          "accepted",
		Title:           "Verified recall " + recallID,
		Body:            "This recall is bound to host-built evidence.",
		SourceSessionID: sessionID,
		Transferable:    true,
		ProvenanceOK:    true,
		Evidence:        evidence,
	})
	require.NoError(t, err)
	return metadata
}
