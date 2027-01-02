package pi

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/piroamfixture"
)

const piRoamCorpusSession = "01a2a8b5-9759-7720-8710-bd6a984e29f6"

// newPiRoamStore creates an empty session store and returns its path and a
// connection that stays open until the test ends, as a running Pi Roam's does.
func newPiRoamStore(t *testing.T, root, session string) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(root, "default", "workers", session, "store.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), "PRAGMA journal_mode = WAL;"+piroamfixture.Schema)
	require.NoError(t, err)
	return path, db
}

func parsePiRoamRoot(t *testing.T, root string) []parser.ParseResult {
	t.Helper()
	provider, ok := newTestProvider(parser.AgentPiRoam, parser.ProviderConfig{Roots: []string{root}, Machine: "devbox"})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Fingerprint: fingerprint})
	require.NoError(t, err)
	var results []parser.ParseResult
	for _, result := range outcome.Results {
		results = append(results, result.Result)
	}
	return results
}

// The corpus store was written by Pi Roam itself, with a scripted model.
func TestPiRoamRecordedStore(t *testing.T) {
	t.Parallel()
	results := parsePiRoamRoot(t, filepath.Join("..", "testdata", "data-version-corpus", "pi-roam"))
	require.Len(t, results, 3)

	main := results[0]
	mainID := "pi-roam:" + piRoamCorpusSession
	assert.Equal(t, mainID, main.Session.ID)
	assert.Equal(t, "devbox", main.Session.Machine)
	assert.Equal(t, "Hello from a made-up person", main.Session.FirstMessage)
	assert.Empty(t, main.Session.ParentSessionID)
	assert.Equal(t, len(main.Messages), main.Session.MessageCount)
	assert.True(t, main.Session.EndedAt.After(main.Session.StartedAt))

	var cost int64
	var boundaries []string
	roles := map[parser.RoleType]int{}
	for i, m := range main.Messages {
		assert.Equal(t, i, m.Ordinal)
		assert.NotContains(t, m.Content, "<sender")
		roles[m.Role]++
		if recorded, ok := m.RecordedCost(); ok {
			cost += recorded.Microdollars
		}
		if m.IsCompactBoundary {
			boundaries = append(boundaries, m.Content)
		}
	}
	assert.Equal(t, int64(42_000), cost, "recorded microdollars")
	require.Len(t, boundaries, 2)
	assert.Contains(t, boundaries[0], "Synthetic summary: apples were counted.")
	assert.Equal(t, "Synthetic handoff text", boundaries[1])

	call := main.Messages[3]
	require.Len(t, call.ToolCalls, 1)
	assert.Equal(t, "codemode", call.ToolCalls[0].ToolName)
	assert.Equal(t, "I will call a tool.", call.ThinkingText)
	assert.Equal(t, "faux-1", call.Model)
	assert.Equal(t, 35, call.OutputTokens)
	result := main.Messages[4]
	require.Len(t, result.ToolResults, 1)
	assert.Equal(t, call.ToolCalls[0].ToolUseID, result.ToolResults[0].ToolUseID)
	assert.Equal(t, "completed", result.ToolResults[0].Status)

	// A forked subagent holds its own entries only, so nothing counts twice.
	for i, want := range []string{"Count the apples", "Count the pears"} {
		sub := results[i+1]
		assert.Equal(t, mainID+[]string{"-23", "-51"}[i], sub.Session.ID)
		assert.Equal(t, mainID, sub.Session.ParentSessionID)
		assert.Equal(t, parser.RelSubagent, sub.Session.RelationshipType)
		assert.Equal(t, want, sub.Session.FirstMessage)
		assert.Len(t, sub.Messages, 2)
		assert.Equal(t, parser.SourceSubtypeHarnessMessage, sub.Messages[0].SourceSubtype)
	}
}

func TestPiRoamNativeToolResultImage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	_, store := newPiRoamStore(t, root, "screenshot")
	piroamfixture.InsertEntry(t, store, 7, 1, `{"kind":"pi.harness.input","data":{"author":{"kind":"person"}},"model":[{"role":"user","content":"Show a screenshot"}]}`)
	piroamfixture.InsertEntry(t, store, 8, 1, `{"kind":"pi.tool.result","model":[{"role":"toolResult","toolCallId":"read","toolName":"read","content":[{"type":"image","mimeType":"image/png","data":"AAEC"}]}]}`)
	parsed := parsePiRoamRoot(t, root)
	require.Len(t, parsed, 1)
	require.Len(t, parsed[0].Messages, 2)
	require.Len(t, parsed[0].Messages[1].ToolResults, 1)
	result := parsed[0].Messages[1].ToolResults[0]
	const want = `[{"image_url":"data:image/png;base64,AAEC","type":"input_image"}]`
	assert.Equal(t, want, result.DecodedContent())
	assert.Equal(t, len(want), result.ContentLength)
}

func TestPiRoamInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, record, content, subtype string
	}{
		{
			name: "person with an image",
			record: `{"kind":"pi.harness.input","data":{"author":{"kind":"person"}},"model":[{"role":"user","content":[` +
				`{"type":"text","text":"<sender kind=\"person\"/>"},{"type":"text","text":"Look"},{"type":"image","data":"AA==","mimeType":"image/png"}]}]}`,
			content: "Look\n[image]",
		},
		{
			name: "person after people chatted",
			record: `{"kind":"pi.harness.input","data":{"author":{"kind":"person"},"chat":{"messages":1}},"model":[{"role":"user","content":[` +
				`{"type":"text","text":"<sender kind=\"person\"/>"},{"type":"text","text":"<chat>Hi all</chat>"},{"type":"text","text":"Look"}]}]}`,
			content: "Look",
		},
		{
			name: "drawn by a plugin",
			record: `{"kind":"acme.report","data":{"harness":"drawn","author":{"kind":"plugin"}},"model":[{"role":"user","content":[` +
				`{"type":"text","text":"<sender kind=\"plugin\"/>"},{"type":"text","text":"Build failed"}]}]}`,
			content: "Build failed",
			subtype: parser.SourceSubtypeHarnessMessage,
		},
		{
			name:    "without a sender",
			record:  `{"kind":"pi.user","model":[{"role":"user","content":[{"type":"text","text":"<sender> is a tag"}]}]}`,
			content: "<sender> is a tag",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			_, db := newPiRoamStore(t, root, "s1")
			piroamfixture.InsertEntry(t, db, 7, 1, tc.record)
			results := parsePiRoamRoot(t, root)
			require.Len(t, results, 1)
			require.Len(t, results[0].Messages, 1)
			assert.Equal(t, tc.content, results[0].Messages[0].Content)
			assert.Equal(t, tc.subtype, results[0].Messages[0].SourceSubtype)
		})
	}
}

func TestPiRoamStoreWithoutTranscript(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	_, db := newPiRoamStore(t, root, "s1")
	assert.Empty(t, parsePiRoamRoot(t, root), "no entries")
	_, err := db.ExecContext(t.Context(), `DROP TABLE "pi.harness.durable:entries"`)
	require.NoError(t, err)
	assert.Empty(t, parsePiRoamRoot(t, root), "tables not created yet")
}

func TestPiRoamRejectsUnknownRecordVersion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	_, db := newPiRoamStore(t, root, "s1")
	piroamfixture.InsertEntry(t, db, 7, 1, `{"kind":"pi.assistant"}`)
	_, err := db.ExecContext(t.Context(), `UPDATE "pi.harness.durable:entries" SET "record$v" = 2`)
	require.NoError(t, err)
	provider, ok := newTestProvider(parser.AgentPiRoam, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	_, err = provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	assert.ErrorContains(t, err, "unsupported pi-roam record version 2")
}

func TestPiRoamSources(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "pis [1]")
	store, db := newPiRoamStore(t, root, "01a2-session")
	server := filepath.Join(root, "default", "server", "store.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(server), 0o755))
	require.NoError(t, os.WriteFile(server, nil, 0o600))
	provider, ok := newTestProvider(parser.AgentPiRoam, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, store, sources[0].DisplayPath)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, filepath.Join(root, "default", "workers"), plan.Roots[0].Path)

	for path, want := range map[string]int{store: 1, store + "-wal": 1, store + "-shm": 0, server: 0} {
		changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: path})
		require.NoError(t, err)
		assert.Len(t, changed, want, path)
	}
	for id, want := range map[string]bool{"01a2-session": true, "01a2-session-23": true, "other": false, "../server": false} {
		source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: id})
		require.NoError(t, err)
		assert.Equal(t, want, found, id)
		if want {
			assert.Equal(t, store, source.DisplayPath)
		}
	}

	// Reading a closed store creates an empty WAL, which must not start another parse.
	require.NoError(t, db.Close())
	require.NoError(t, os.WriteFile(store+"-wal", nil, 0o600))
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: store + "-wal"})
	require.NoError(t, err)
	assert.Empty(t, changed)
}
