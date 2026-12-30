package exportdb

import (
	"fmt"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/artifactdb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

// BenchmarkReportingStartFolder measures a schema 9 day export with repository
// touches and sessions whose only project evidence is their starting folder.
func BenchmarkReportingStartFolder(b *testing.B) {
	d := testDB(b)
	require.NoError(b, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(b.Context(), coretest.TestLocalInstallation))
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	for i := range 200 {
		id := fmt.Sprintf("session-%d", i)
		at := date.Add(12*time.Hour + time.Duration(i%55)*time.Minute)
		require.NoError(b, d.UpsertSession(b.Context(), db.Session{
			ID: id, Project: fmt.Sprintf("project-%d", i%20), Agent: "codex", Machine: "local", StartCwd: "/home/example",
			StartedAt: coretest.Ptr(at.Format(time.RFC3339)), EndedAt: coretest.Ptr(at.Add(time.Minute).Format(time.RFC3339)), MessageCount: 2,
		}))
		var calls []db.ToolCall
		if i%2 == 0 {
			calls = []db.ToolCall{{ToolUseID: "read", ToolName: "Read", RepositoryTouches: coretest.TestTouch(fmt.Sprintf("repo-%d", i%10))}}
		}
		require.NoError(b, d.InsertMessages(b.Context(), []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user", Timestamp: at.Format(time.RFC3339)},
			{SessionID: id, Ordinal: 1, Role: "assistant", Timestamp: at.Add(time.Minute).Format(time.RFC3339), Model: "model", ToolCalls: calls},
		}))
	}
	for _, enabled := range []bool{false, true} {
		b.Run(fmt.Sprintf("folder-evidence-%t", enabled), func(b *testing.B) {
			opts := ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true}
			if enabled {
				opts.StartFolders = []string{"/home/example"}
			}
			b.ReportAllocs()
			for b.Loop() {
				day, err := d.ExportReportingDay(b.Context(), opts)
				require.NoError(b, err)
				payload, err := export.MarshalCanonical(day)
				require.NoError(b, err)
				b.ReportMetric(float64(len(payload)), "payload-bytes/op")
			}
		})
	}
}
