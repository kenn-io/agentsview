package copilot

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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

func TestCopilotStoreFreshnessPredecessorErrorsAndTimestampSelection(t *testing.T) {
	t.Run("unreadable predecessor is never cached as verified and recovers on chmod", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 does not block reads on Windows or as root")
		}
		root := t.TempDir()
		sessDir := filepath.Join(root, copilotStateDir, "pred-err")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		require.NoError(t, os.WriteFile(seg1, []byte(`{"type":"session.start","timestamp":"2026-09-04T17:00:00Z","data":{"sessionId":"pred-err"}}`+"\n"), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(
			`{"type":"session.journal_link","timestamp":"2026-09-04T17:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"pred-err","version":1}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-04T17:05:01Z","data":{"content":"hi"}}`+"\n"), 0o644))
		require.NoError(t, os.Chmod(seg1, 0o000))
		t.Cleanup(func() { _ = os.Chmod(seg1, 0o644) })

		cache := newCopilotSourceCache()
		info, err := os.Stat(head)
		require.NoError(t, err)
		fp1, err := cache.transcript(t.Context(), head, info, nil)
		require.NoError(t, err)
		assert.Zero(t, fp1.Stat, "unreadable predecessor must not produce a verified cached stat")
		assert.NotContains(t, cache.transcripts, head)

		require.NoError(t, os.Chmod(seg1, 0o644))
		fp2, err := cache.transcript(t.Context(), head, info, nil)
		require.NoError(t, err)
		assert.NotZero(t, fp2.Stat)
		assert.NotEqual(t, fp1.Hash, fp2.Hash)
	})

	t.Run("hashTranscriptSegment skips journal_link and non-object lines and keeps earliest timestamp across segments", func(t *testing.T) {
		root := t.TempDir()
		sessDir := filepath.Join(root, copilotStateDir, "ts-order")
		require.NoError(t, os.MkdirAll(sessDir, 0o755))
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		// Non-object and journal_link timestamps (2020) must be ignored so a
		// valid post-cutoff session (2026-09-05) still selects store usage.
		require.NoError(t, os.WriteFile(seg1, []byte(
			`["not-an-object"]`+"\n"+
				`{"timestamp":"2020-01-01T00:00:00Z"}`+"\n"+
				`{"type":"session.start","timestamp":"2026-09-05T09:00:00Z","data":{"sessionId":"ts-order"}}`+"\n"), 0o644))
		require.NoError(t, os.WriteFile(head, []byte(
			`{"type":"session.journal_link","timestamp":"2020-01-01T00:00:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"ts-order","version":1}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-09-05T10:00:00Z","data":{"content":"hi"}}`+"\n"), 0o644))

		cache := newCopilotSourceCache()
		info, err := os.Stat(head)
		require.NoError(t, err)
		fpPost, err := cache.transcript(t.Context(), head, info, nil)
		require.NoError(t, err)
		assert.True(t, fpPost.UsesStore, "invalid/journal_link pre-cutoff timestamps must not disable store pricing for a post-cutoff session")

		// Pre-store valid timestamp in predecessor (2025) must win over
		// post-store timestamp in head (2026).
		require.NoError(t, os.WriteFile(seg1, []byte(
			`["not-an-object"]`+"\n"+
				`{"timestamp":"2020-01-01T00:00:00Z"}`+"\n"+
				`{"type":"session.start","timestamp":"2025-01-01T10:00:00Z","data":{"sessionId":"ts-order"}}`+"\n"), 0o644))
		cache = newCopilotSourceCache()
		fp, err := cache.transcript(t.Context(), head, info, nil)
		require.NoError(t, err)
		assert.False(t, fp.UsesStore, "earliest valid event timestamp in predecessor (2025) must disable store pricing")

		// Verify FileStatTupleHasher produces the exact same digest as FileStatTupleDigest.
		h := parser.NewFileStatTupleHasher(0xC3)
		h.AddPath(head)
		h.AddPath(seg1)
		assert.Equal(t, parser.FileStatTupleDigest(0xC3, head, seg1), h.Sum64())
	})
}
