package remotesync

import (
	"database/sql"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestImporterUsesRecordedProjectWithoutLocalGitDiscovery(t *testing.T) {
	for _, tc := range []struct {
		agent    parser.AgentType
		filename string
		id       string
		body     string
	}{
		{
			agent: parser.AgentEvener, filename: "demo.transcript.jsonl", id: "evener:demo",
			body: `{"kind":"header","format_version":2,"session_id":"demo","created_at":"2026-09-01T10:00:00Z","working_dir":%s}
{"kind":"entry","seq":1,"turn":{"kind":"USER_INPUT","timestamp":"2026-09-01T10:01:00Z","message":{"content":[{"kind":"text","text":"Remote session content"}]}}}
`,
		},
		{
			agent: parser.AgentCodex, filename: "rollout-2026-09-01T10-00-00-11111111-2222-4333-8444-555555555555.jsonl", id: "codex:11111111-2222-4333-8444-555555555555",
			body: `{"type":"session_meta","payload":{"id":"11111111-2222-4333-8444-555555555555","cwd":%s,"timestamp":"2026-09-01T10:00:00Z"}}
{"type":"response_item","timestamp":"2026-09-01T10:01:00Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Remote session content"}]}}
`,
		},
		{
			agent: parser.AgentCommandCode, filename: "project/demo.jsonl", id: "commandcode:demo",
			body: `{"id":"m1","timestamp":"2026-09-01T10:00:00Z","sessionId":"demo","role":"user","content":[{"type":"text","text":"Remote session content"}],"metadata":{"cwd":%s}}
`,
		},
		{
			agent:    parser.AgentOpenHands,
			filename: "086c7ecf6cb746b69fbcb900358d1247/events/event-00000.json",
			id:       "openhands:086c7ecf-6cb7-46b6-9fbc-b900358d1247",
			body: `{"id":"e0","timestamp":"2026-09-01T10:00:00Z","source":"environment",
"observation":{"content":[{"type":"text","text":"Remote session content"}],
"metadata":{"working_dir":%s},"kind":"TerminalObservation"},"kind":"ObservationEvent"}`,
		},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "local-repository")
			cwd := filepath.Join(repo, "recorded-project")
			// Plain directories exercise project discovery without invoking Git.
			require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
			require.NoError(t, os.MkdirAll(cwd, 0o755))
			cwdJSON, err := json.Marshal(cwd)
			require.NoError(t, err)
			extracted := t.TempDir()
			const remoteDir = "/remote/sessions"
			sessions := remappedRemotePath(extracted, remoteDir)
			require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(sessions, tc.filename)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(sessions, tc.filename),
				[]byte(fmt.Sprintf(tc.body, cwdJSON)), 0o600))

			for _, mode := range []string{"full", "delta"} {
				t.Run(mode, func(t *testing.T) {
					database := dbtest.OpenTestDB(t)
					importer := Importer{
						Host: "source-host", DB: database, Root: extracted,
						Targets: TargetSet{Dirs: map[parser.AgentType][]string{tc.agent: {remoteDir}}},
					}
					var stats SyncStats
					var err error
					if mode == "full" {
						stats, err = importer.ImportExtracted(t.Context(), importer.Targets, extracted)
					} else {
						journalPath, pathErr := mirrorRelativeLocalChangePath(extracted, filepath.Join(sessions, tc.filename))
						require.NoError(t, pathErr)
						pending, prepareErr := importer.PreparePending(t.Context(), DeltaImportRequest{
							Journal: MirrorChangeJournal{
								Version: mirrorJournalVersion,
								Entries: []MirrorChangeEntry{{Path: journalPath}},
							},
						})
						require.NoError(t, prepareErr)
						stats, err = pending.Execute(t.Context())
					}

					require.NoError(t, err)
					require.Zero(t, stats.Failed)
					require.Equal(t, 1, stats.SessionsSynced)
					session, err := database.GetSessionFull(t.Context(), "source-host~"+tc.id)
					require.NoError(t, err)
					require.NotNil(t, session)
					assert.Equal(t, "recorded_project", session.Project)
					messages, err := database.GetMessages(t.Context(), session.ID, 0, 100, true)
					require.NoError(t, err)
					require.Len(t, messages, 1)
					assert.Equal(t, "Remote session content", messages[0].Content)
				})
			}
		})
	}
}

func TestImporterPreservesAntigravityRemoteCwdWithoutLocalGitDiscovery(t *testing.T) {
	const convID = "55555555-6666-4777-8888-999999999999"
	writeStepsDB := func(t *testing.T, dbPath string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
		conn, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		defer func() { require.NoError(t, conn.Close()) }()
		_, err = conn.ExecContext(t.Context(),
			`CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, step_payload BLOB)`)
		require.NoError(t, err)
		field := func(num int, value []byte) []byte {
			out := binary.AppendUvarint(nil, uint64(num<<3|2))
			out = binary.AppendUvarint(out, uint64(len(value)))
			return append(out, value...)
		}
		payload := binary.AppendUvarint([]byte{0x08}, 14)
		payload = append(payload, field(19, field(3, field(1, []byte("Remote antigravity prompt"))))...)
		_, err = conn.ExecContext(t.Context(),
			`INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 14, ?)`, payload)
		require.NoError(t, err)
	}
	workspaceURI := func(path string) string {
		slash := filepath.ToSlash(path)
		if !strings.HasPrefix(slash, "/") {
			slash = "/" + slash
		}
		return (&url.URL{Scheme: "file", Path: slash}).String()
	}

	for _, tc := range []struct {
		agent parser.AgentType
		id    string
	}{
		{agent: parser.AgentAntigravity, id: "antigravity:" + convID},
		{agent: parser.AgentAntigravityCLI, id: "antigravity-cli:" + convID},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "local-repository")
			cwd := filepath.Join(repo, "recorded-project")
			require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
			require.NoError(t, os.MkdirAll(cwd, 0o755))

			extracted := t.TempDir()
			const remoteDir = "/remote/antigravity"
			sessions := remappedRemotePath(extracted, remoteDir)
			dbPath := filepath.Join(sessions, "conversations", convID+".db")
			writeStepsDB(t, dbPath)
			testjsonl.WriteAntigravitySummaries(t, sessions, map[string]testjsonl.AntigravitySummary{
				convID: {WorkspaceURIs: fmt.Sprintf(`[%q]`, workspaceURI(cwd))},
			})

			for _, mode := range []string{"full", "delta"} {
				t.Run(mode, func(t *testing.T) {
					database := dbtest.OpenTestDB(t)
					importer := Importer{
						Host: "source-host", DB: database, Root: extracted,
						Targets: TargetSet{Dirs: map[parser.AgentType][]string{tc.agent: {remoteDir}}},
					}
					var stats SyncStats
					var err error
					if mode == "full" {
						stats, err = importer.ImportExtracted(t.Context(), importer.Targets, extracted)
					} else {
						journalPath, pathErr := mirrorRelativeLocalChangePath(extracted, dbPath)
						require.NoError(t, pathErr)
						pending, prepareErr := importer.PreparePending(t.Context(), DeltaImportRequest{
							Journal: MirrorChangeJournal{
								Version: mirrorJournalVersion,
								Entries: []MirrorChangeEntry{{Path: journalPath}},
							},
						})
						require.NoError(t, prepareErr)
						stats, err = pending.Execute(t.Context())
					}

					require.NoError(t, err)
					require.Zero(t, stats.Failed)
					require.Equal(t, 1, stats.SessionsSynced)
					session, err := database.GetSessionFull(t.Context(), "source-host~"+tc.id)
					require.NoError(t, err)
					require.NotNil(t, session)
					assert.Equal(t, cwd, session.Cwd)
					assert.Equal(t, "recorded_project", session.Project)
					snapshots, err := database.ListSessionProjectIdentitySnapshotsByID(t.Context(), []string{session.ID})
					require.NoError(t, err)
					snapshot, ok := snapshots[session.ID]
					require.True(t, ok)
					assert.Equal(t, cwd, snapshot.RootPath)
				})
			}
		})
	}
}
