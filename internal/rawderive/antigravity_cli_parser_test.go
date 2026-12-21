package rawderive

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawsync"
)

func TestHostedAntigravityUnsupportedPreviewPreservesAndRetries(t *testing.T) {
	t.Setenv("ANTIGRAVITY_KEY", "")
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	primary := filepath.Join(root, "conversations", id+".pb")
	writePiDeriveFixture(t, primary, "synthetic encrypted placeholder")
	provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	raw, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, raw.Sources, 1)
	base, objects := manifestFromCapturePlan(t, parser.AgentAntigravityCLI, provider, raw.Sources[0])
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)
	stored := "existing content"
	for _, tc := range []struct {
		version   string
		wantRetry bool
	}{{"2", true}, {"1", false}} {
		body := []byte(`{"version":` + tc.version + `,"strings":["replacement content"]}`)
		ref := objectRefForBytes(t, body)
		objects[ref] = body
		entries := append([]rawsync.Entry(nil), base.Manifest.Entries...)
		entries = append(entries, rawsync.Entry{Path: "conversations/" + id + ".preview.json", Type: "file", Length: int64(len(body)), Objects: []rawsync.ObjectRef{ref}})
		manifest := parserTestManifest(t, parser.AgentAntigravityCLI, base.Manifest.SourceKey, entries)
		lease := workerTestLease()
		lease.ManifestID = manifest.ManifestID
		queue := &workerQueueFixture{leases: []JobLease{lease}}
		worker := newWorkerForTest(t, queue,
			manifestSourceFunc(func(context.Context, JobLease) (rawsync.CanonicalManifest, error) { return manifest, nil }),
			&Materializer{Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20},
			dispatch,
			projectionSinkFunc(func(_ context.Context, _ JobLease, _ rawsync.CanonicalManifest, parsed ParsedManifest) error {
				require.Len(t, parsed.Outcome.Results, 1)
				require.NotEmpty(t, parsed.Outcome.Results[0].Result.Messages)
				stored = parsed.Outcome.Results[0].Result.Messages[0].Content
				return nil
			}),
		)
		result, err := worker.RunBatch(t.Context())
		if tc.wantRetry {
			require.Error(t, err)
			assert.Equal(t, 1, result.Retried)
			require.Len(t, queue.retries, 1)
			assert.Equal(t, "existing content", stored)
		} else {
			require.NoError(t, err)
			assert.Equal(t, 1, result.Succeeded)
			assert.Contains(t, stored, "replacement content")
		}
	}
}

func TestProviderParserHostedAntigravityCLI(t *testing.T) {
	for _, sqlite := range []bool{false, true} {
		for _, nested := range []bool{false, true} {
			t.Run(map[bool]string{false: "standalone", true: "T3 instance"}[nested], func(t *testing.T) {
				configured := t.TempDir()
				root := configured
				if nested {
					configured = filepath.Join(configured, "providers", "antigravity")
					root = filepath.Join(configured, "aaaaaaaaaaaaaaaa", "antigravity-acp")
				}
				const id = "11111111-2222-3333-4444-555555555551"
				primary := filepath.Join(root, "conversations", id+".pb")
				writePiDeriveFixture(t, primary, "synthetic encrypted placeholder")
				if sqlite {
					primary = filepath.Join(root, "conversations", id+".db")
					db, err := sql.Open("sqlite3", primary)
					require.NoError(t, err)
					_, err = db.ExecContext(t.Context(), `CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_type INTEGER, status INTEGER, has_subtrajectory NUMERIC, metadata BLOB, error_details BLOB, permissions BLOB, task_details BLOB, render_info BLOB, step_payload BLOB, step_format INTEGER); INSERT INTO steps(idx,step_type,step_payload) VALUES (0,14,X'0001')`)
					require.NoError(t, err)
					require.NoError(t, db.Close())
					writePiDeriveFixture(t, filepath.Join(root, "conversations", id+".trajectory.json"), `{"trajectoryId":"traj","cascadeId":"`+id+`","steps":[{"type":"CORTEX_STEP_TYPE_USER_INPUT","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-06-10T20:40:00Z"},"userInput":{"userResponse":"archive this conversation"}},{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-06-10T20:41:00Z"},"plannerResponse":{"response":"archived","toolCalls":[{"name":"run_command","argumentsJson":"{\"command\":\"ls\"}","id":"tc-1"}]}}]}`)
				}
				writePiDeriveFixture(t, filepath.Join(root, "brain", id, "task.md"), "# Archive the conversation\nKeep the transcript available.")
				writePiDeriveFixture(t, filepath.Join(root, "history.jsonl"), `{"display":"archive this conversation","timestamp":1779000000000,"workspace":"/work/demo","conversationId":"`+id+`"}`+"\n")
				provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{configured}, Machine: "collector"})
				require.True(t, ok)
				ordinary, err := provider.Discover(t.Context())
				require.NoError(t, err)
				require.Len(t, ordinary, 1)
				local, err := provider.Parse(parser.WithoutFilesystemProjectDiscovery(t.Context()), parser.ParseRequest{Source: ordinary[0]})
				require.NoError(t, err)
				require.Len(t, local.Results, 1)
				raw, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
				require.NoError(t, err)
				require.Len(t, raw.Sources, 1)
				manifest, objects := manifestFromCapturePlan(t, parser.AgentAntigravityCLI, provider, raw.Sources[0])
				require.NoError(t, os.RemoveAll(configured))
				hosted := derivePiManifest(t, manifest, objects)
				require.Len(t, hosted.Outcome.Results, 1)
				if sqlite {
					assert.True(t, hosted.Outcome.ForceReplace)
				}
				got := hosted.Outcome.Results[0].Result
				assert.Equal(t, local.Results[0].Result.Messages, got.Messages)
				assert.Equal(t, local.Results[0].Result.UsageEvents, got.UsageEvents)
				expected := local.Results[0].Result.Session
				expected.Machine = got.Session.Machine
				expected.File = got.Session.File
				assert.Equal(t, expected, got.Session)
				assert.Equal(t, primary, got.Session.File.Path)
			})
		}
	}
}

func TestProviderParserHostedAntigravityCLIKeyedPreview(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	primary := filepath.Join(root, "conversations", id+".pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
	key := bytes.Repeat([]byte{0x42}, 32)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	text := "Synthetic assistant response long enough to appear in the transcript preview."
	plain := append([]byte{10, byte(len(text))}, []byte(text)...)
	nonce := bytes.Repeat([]byte{1}, gcm.NonceSize())
	require.NoError(t, os.WriteFile(primary, append(nonce, gcm.Seal(nil, nonce, plain, nil)...), 0o600))
	t.Setenv("ANTIGRAVITY_KEY", base64.StdEncoding.EncodeToString(key))
	provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	raw, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, raw.Sources, 1)
	local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: raw.Sources[0]})
	require.NoError(t, err)
	require.Len(t, local.Results, 1)
	manifest, objects := manifestFromCapturePlan(t, parser.AgentAntigravityCLI, provider, raw.Sources[0])
	t.Setenv("ANTIGRAVITY_KEY", "")
	require.NoError(t, os.RemoveAll(root))
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	assert.Equal(t, local.Results[0].Result.Messages, hosted.Outcome.Results[0].Result.Messages)
}

func TestHostedAntigravityImplicitKeyLossRetainsMembership(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	primary := filepath.Join(root, "implicit", id+".pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
	key := bytes.Repeat([]byte{0x42}, 32)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	text := "Synthetic assistant response long enough to appear in the transcript preview."
	nonce := bytes.Repeat([]byte{1}, gcm.NonceSize())
	plain := append([]byte{10, byte(len(text))}, []byte(text)...)
	require.NoError(t, os.WriteFile(primary, append(nonce, gcm.Seal(nil, nonce, plain, nil)...), 0o600))
	t.Setenv("ANTIGRAVITY_KEY", base64.StdEncoding.EncodeToString(key))
	provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	raw, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, raw.Sources, 1)
	first, objects := manifestFromCapturePlan(t, parser.AgentAntigravityCLI, provider, raw.Sources[0])
	captured := derivePiManifest(t, first, objects)
	require.Len(t, captured.Outcome.Results, 1)
	t.Setenv("ANTIGRAVITY_KEY", "")
	second, objects := manifestFromCapturePlan(t, parser.AgentAntigravityCLI, provider, raw.Sources[0])
	missing := derivePiManifest(t, second, objects)
	assert.Empty(t, missing.Outcome.Results)
	assert.False(t, missing.Outcome.ForceReplace, "a skipped unreadable implicit session must remain archived")
	assert.True(t, missing.Outcome.ResultSetComplete)
}
