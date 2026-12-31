package claude

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func uploadIdentityTranscript(sessionID, marker, secondID string) string {
	markerField := ""
	if marker != "" {
		markerField = `,"isSidechain":` + marker
	}
	if secondID == "" {
		secondID = sessionID
	}
	return fmt.Sprintf(
		`{"type":"user","uuid":"u1","timestamp":"2026-01-01T00:00:00Z","sessionId":%q%s,"message":{"content":"hello"}}
{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T00:00:01Z","sessionId":%q%s,"message":{"content":[{"type":"text","text":"hi"}]}}`+"\n",
		sessionID, markerField, secondID, markerField,
	)
}

func parseClaudeUploadIdentityFixture(t *testing.T, filename, content string) []parser.ParseResult {
	t.Helper()
	path := filepath.Join(t.TempDir(), filename+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	results, _, err := ClaudeParseFile(t.Context(), path, "project", "remote", ClaudeParseOptions{uploadIdentity: true})
	require.NoError(t, err)
	return results
}

func TestClaudeUploadIdentityAdoptsExplicitRootAndDerivesFork(t *testing.T) {
	t.Parallel()
	lines := []string{
		`{"type":"user","uuid":"u1","timestamp":"2026-01-01T00:00:00Z","sessionId":"root-stable","isSidechain":false,"message":{"content":"root"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T00:00:01Z","sessionId":"root-stable","isSidechain":false,"message":{"content":[{"type":"text","text":"root answer"}]}}`,
	}
	for _, branch := range []string{"b", "c"} {
		parent := "a1"
		for i := 1; i <= 4; i++ {
			uuid := branch + strconv.Itoa(i)
			lines = append(lines, fmt.Sprintf(`{"type":"user","uuid":%q,"parentUuid":%q,"timestamp":"2026-01-01T00:00:%02dZ","sessionId":"root-stable","isSidechain":false,"message":{"content":"%s"}}`, uuid, parent, i+1, uuid))
			assistant := branch + "a" + strconv.Itoa(i)
			lines = append(lines, fmt.Sprintf(`{"type":"assistant","uuid":%q,"parentUuid":%q,"timestamp":"2026-01-01T00:00:%02dZ","sessionId":"root-stable","isSidechain":false,"message":{"content":[{"type":"text","text":"answer"}]}}`, assistant, uuid, i+1))
			parent = assistant
		}
	}
	results := parseClaudeUploadIdentityFixture(t, "transport-name", strings.Join(lines, "\n")+"\n")
	require.Len(t, results, 2)
	assert.Equal(t, "root-stable", results[0].Session.ID)
	assert.Empty(t, results[0].Session.ParentSessionID)
	assert.Equal(t, "root-stable-c1", results[1].Session.ID)
	assert.Equal(t, "root-stable", results[1].Session.ParentSessionID)
	assert.Equal(t, parser.RelFork, results[1].Session.RelationshipType)
}

func TestClaudeUploadIdentityRequiresStableStrictRootEvidence(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{"sidechain", uploadIdentityTranscript("parent", "true", "parent")},
		{"markerless", uploadIdentityTranscript("root", "", "root")},
		{"mixed IDs", uploadIdentityTranscript("root", "false", "other")},
		{"invalid ID", uploadIdentityTranscript("bad/id", "false", "bad/id")},
		{"missing ID", strings.Replace(uploadIdentityTranscript("root", "false", "root"), `,"sessionId":"root","isSidechain"`, `,"isSidechain"`, 1)},
		{"string marker", uploadIdentityTranscript("root", `"false"`, "root")},
		{"null marker", uploadIdentityTranscript("root", "null", "root")},
		{"reserved device", uploadIdentityTranscript("CON", "false", "CON")},
		{"reserved COM1", uploadIdentityTranscript("COM1", "false", "COM1")},
		{"reserved LPT9", uploadIdentityTranscript("LPT9", "false", "LPT9")},
		{"too long", uploadIdentityTranscript(strings.Repeat("a", 250), "false", strings.Repeat("a", 250))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results := parseClaudeUploadIdentityFixture(t, "transport-name", tt.content)
			require.Len(t, results, 1)
			assert.Equal(t, "transport-name", results[0].Session.ID)
		})
	}
}

func TestClaudeUploadIdentityAllows249ByteID(t *testing.T) {
	t.Parallel()
	id := strings.Repeat("a", 249)
	results := parseClaudeUploadIdentityFixture(t, "transport-name", uploadIdentityTranscript(id, "false", id))
	require.Len(t, results, 1)
	assert.Equal(t, id, results[0].Session.ID)
}

func TestClaudeUploadIdentityIgnoresStagedCompanionPath(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "project", "subagents")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "agent-root.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(uploadIdentityTranscript("root-stable", "false", "root-stable")), 0o644))
	results, _, err := ClaudeParseFile(t.Context(), path, "project", "remote", ClaudeParseOptions{uploadIdentity: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, results[0].Session.ParentSessionID)
	assert.Equal(t, parser.RelNone, results[0].Session.RelationshipType)
}

func TestClaudeUploadIdentityAllowsNonReservedDevicePrefixes(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"COM0", "COMA", "LPT0", "LPTA"} {
		results := parseClaudeUploadIdentityFixture(t, "transport-name", uploadIdentityTranscript(id, "false", id))
		require.Len(t, results, 1)
		assert.Equal(t, id, results[0].Session.ID)
	}
}

func TestClaudeLocalProviderPreservesFilenameIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "-Users-dev-demo", "transport-name.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(uploadIdentityTranscript("embedded", "false", "embedded")), 0o644))
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "transport-name", outcome.Results[0].Result.Session.ID)
}

func TestClaudeUploadedTranscriptLinksLaunchedHelper(t *testing.T) {
	t.Parallel()
	content := `{"type":"derived-from","v":1,"sessions":[{"id":"launcher","via":"subprocess","started":"helper"}]}` + "\n" +
		`{"type":"user","uuid":"u1","parentUuid":null,"sessionId":"helper","isSidechain":false,"timestamp":"2026-01-01T10:00:00Z","message":{"content":"review this"}}` + "\n"
	path := filepath.Join(t.TempDir(), "helper.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{})
	require.True(t, ok)
	uploaded, err := provider.(ClaudeUploadParser).ParseUploadedTranscript(t.Context(), path, "chosen-project", "remote")
	require.NoError(t, err)
	require.Len(t, uploaded, 1)
	assert.Equal(t, parser.RelSubagent, uploaded[0].Session.RelationshipType)
	assert.Equal(t, "launcher", uploaded[0].Session.ParentSessionID)
}

func uploadMarkedForkTranscript(lines ...string) string {
	copied := `{"type":"user","uuid":"u1","parentUuid":null,"sessionId":"actual-fork","isSidechain":false,"forkedFrom":{"sessionId":"parent"},"timestamp":"2026-01-01T10:00:00Z","message":{"content":"copied"}}`
	return strings.Join(append([]string{copied}, lines...), "\n") + "\n"
}

func TestClaudeUploadedMarkedForkUsesItsOwnIdentity(t *testing.T) {
	own := `{"type":"user","uuid":"u2","parentUuid":"u1","sessionId":"actual-fork","isSidechain":false,"timestamp":"2026-01-01T11:00:00Z","message":{"content":"own prompt"}}`
	for _, tt := range []struct {
		name, file, content string
		own                 []string
	}{
		{"named for the marked parent", "parent.jsonl", uploadMarkedForkTranscript(own), []string{"own prompt"}},
		{"pure copy under a transport name", "upload.jsonl", uploadMarkedForkTranscript(), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tt.file)
			require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))
			results, _, err := ClaudeParseFile(t.Context(), path, "project", "local", ClaudeParseOptions{uploadIdentity: true, recordedLineage: true})
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, "actual-fork", results[0].Session.ID)
			assert.Equal(t, "parent", results[0].Session.ParentSessionID)
			assert.Equal(t, tt.own, ownLines(results))
		})
	}
}
