package copilot

import (
	"crypto/sha256"
	"encoding/hex"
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

func TestCopilotStoreFingerprintWorkScalesWithChangedUsage(t *testing.T) {
	for _, count := range []int{8, 800} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			root := t.TempDir()
			store := createCopilotUsageStore(t, root)
			tx, err := store.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			for i := range count {
				id := fmt.Sprintf("session-%04d", i)
				_, err := tx.ExecContext(t.Context(), `INSERT INTO sessions VALUES (?);
     INSERT INTO assistant_usage_events(session_id,model,input_tokens,output_tokens,created_at)
     VALUES (?, 'gpt-5.4', 100, 3, '2026-09-04T17:00:02Z')`, id, id)
				require.NoError(t, err)
				path := filepath.Join(root, copilotStateDir, id, "events.jsonl")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				text := fmt.Sprintf("{\"type\":\"session.start\",\"timestamp\":\"2026-09-04T17:00:00Z\",\"data\":{\"sessionId\":%q}}\n", id) +
					fmt.Sprintf("{\"type\":\"assistant.message\",\"timestamp\":\"2026-09-04T17:00:01Z\",\"data\":{\"content\":%q,\"outputTokens\":3}}\n", strings.Repeat("x", 8192))
				require.NoError(t, os.WriteFile(path, []byte(text), 0o644))
			}
			require.NoError(t, tx.Commit())
			provider := newCopilotTestProvider(t, root)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			before := make(map[string]parser.SourceFingerprint)
			for _, source := range sources {
				fp, err := provider.Fingerprint(t.Context(), source)
				require.NoError(t, err)
				before[source.Key] = fp
			}
			// A fresh provider restores transcript metadata from the archive's
			// fingerprint but independently rebuilds usage hashes from the store.
			cold := newCopilotTestProvider(t, root)
			for _, source := range sources {
				fp, err := cold.FingerprintWithStored(t.Context(), source, func(path string) (string, bool) {
					stored, ok := before[path]
					return stored.Hash, ok
				})
				require.NoError(t, err)
				assert.Equal(t, before[source.Key], fp)
			}
			assert.Zero(t, cold.sources.cache.transcriptBytes)
			provider = cold
			cache := provider.sources.cache
			bytesBefore, rowsBefore := cache.transcriptBytes, cache.usageRows
			_, err = store.ExecContext(t.Context(), `INSERT INTO assistant_usage_events(session_id,model,input_tokens,output_tokens,created_at)
    VALUES ('session-0000','gpt-5.4',100,7,'2026-09-04T17:00:03Z')`)
			require.NoError(t, err)
			changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: filepath.Join(root, "session-store.db-wal"), EventKind: "write"})
			require.NoError(t, err)
			var changedKeys []string
			for _, source := range changed {
				fp, err := provider.Fingerprint(t.Context(), source)
				require.NoError(t, err)
				if fp.Hash != before[source.Key].Hash {
					changedKeys = append(changedKeys, source.Key)
				}
				assert.Equal(t, before[source.Key].MTimeNS, fp.MTimeNS)
			}
			assert.Equal(t, []string{filepath.Join(root, copilotStateDir, "session-0000", "events.jsonl")}, changedKeys)
			assert.Zero(t, cache.transcriptBytes-bytesBefore, "a store-only event must not reread transcript payloads")
			assert.Equal(t, int64(2), cache.usageRows-rowsBefore, "only the changed session's two usage rows are read")
		})
	}
}

func TestCopilotStoreFreshnessPreservesIdentityAndRefreshesV4Fingerprint(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := createCopilotUsageStore(t, root)
	_, err := store.ExecContext(t.Context(), `INSERT INTO sessions VALUES ('renamed');
		INSERT INTO assistant_usage_events(session_id,model,input_tokens,output_tokens,created_at)
		VALUES ('renamed', 'gpt-5.4', 100, 3, '2026-09-04T17:00:02Z')`)
	require.NoError(t, err)

	path := filepath.Join(root, copilotStateDir, "renamed.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	rawTranscript := []byte(
		`{"type":"session.start","timestamp":"2026-09-04T17:00:00Z","data":{"sessionId":"real"}}{"type":"user.message","timestamp":"2026-09-04T17:00:01Z","data":{"content":"Hello"}}` + "\n",
	)
	require.NoError(t, os.WriteFile(path, rawTranscript, 0o644))
	info, err := os.Stat(path)
	require.NoError(t, err)
	stat := parser.FileStatTupleDigest(0xC3, path)
	require.NotZero(t, stat)
	sum := sha256.Sum256(rawTranscript)
	size, mtime := CopilotCompositeFileStat(path, info)
	stalePayload, err := (copilotTranscriptFingerprint{
		Stat:      stat,
		Size:      size,
		Mtime:     mtime,
		Hash:      hex.EncodeToString(sum[:]),
		SessionID: "renamed",
		UsesStore: false,
	}).encode()
	require.NoError(t, err)

	// Stale v4 and v5 fingerprints with matching stat/size/mtime/hash but
	// UsesStore=false from before trailing-record recovery must not be reused.
	for _, staleVersion := range []string{"v4", "v5"} {
		provider := newCopilotTestProvider(t, root)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)

		staleFP := fmt.Sprintf("copilot-session:%s:%s:", staleVersion, stalePayload)
		fpBefore, err := provider.FingerprintWithStored(t.Context(), sources[0], func(string) (string, bool) {
			return staleFP, true
		})
		require.NoError(t, err)
		assert.Equal(t, "renamed", provider.sources.cache.transcripts[path].SessionID, staleVersion)
		assert.True(t, provider.sources.cache.transcripts[path].UsesStore, staleVersion)
		assert.True(t, strings.HasPrefix(fpBefore.Hash, "copilot-session:v6:"), staleVersion)
	}

	provider := newCopilotTestProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fpBefore, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	// Parser and freshness must agree on session identity ("copilot:renamed").
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Machine: "local"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "copilot:renamed", outcome.Results[0].Result.Session.ID)

	_, err = store.ExecContext(t.Context(), `INSERT INTO assistant_usage_events(session_id,model,input_tokens,output_tokens,created_at)
		VALUES ('renamed', 'gpt-5.4', 100, 9, '2026-09-04T17:00:05Z')`)
	require.NoError(t, err)
	fpAfter, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, fpBefore.Hash, fpAfter.Hash, "usage-store change must refresh fingerprint")
}
