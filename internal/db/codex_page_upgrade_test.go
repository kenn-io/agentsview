package db

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCodexPageUpgradeSkipsFilenameOnlyMetadataMappings(t *testing.T) {
	for _, version := range []int{134, 135, 136} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			ctx := t.Context()
			src := testDB(t)
			path := filepath.Join(t.TempDir(), "rollout-2026-09-01T10-00-00-22222222-2222-4222-8222-222222222222.jsonl")
			insertSession(t, src, "codex:11111111-1111-4111-8111-111111111111_22222222-2222-4222-8222-222222222222", "project", func(s *Session) {
				s.Agent, s.FilePath = "codex", &path
			})
			_, err := src.Writer().Exec(ctx, "PRAGMA user_version="+strconv.Itoa(version))
			require.NoError(t, err)
			dst := testDB(t)
			insertSession(t, dst, "codex:22222222-2222-4222-8222-222222222222", "project", func(s *Session) {
				s.Agent = "codex"
				s.FilePath = new(filepath.Join(t.TempDir(), filepath.Base(path)))
			})
			conn, err := dst.Writer().Conn(ctx)
			require.NoError(t, err)
			defer conn.Close()
			_, err = conn.ExecContext(ctx, "ATTACH DATABASE ? AS old_db", src.Path())
			require.NoError(t, err)
			_, err = PrepareCodexSessionIDMap(ctx, conn, false)
			require.NoError(t, err)
			var mappings int
			require.NoError(t, conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM _codex_session_ids").Scan(&mappings))
			assert.Zero(t, mappings, "a filename alone cannot prove a thread correction")
			_, err = conn.ExecContext(ctx, DropCodexSessionIDMapSQL+"; DETACH DATABASE old_db")
			require.NoError(t, err)
		})
	}
}

func TestCodexPageUpgradeRetainsRecallEvidence(t *testing.T) {
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const page = thread + "_22222222-2222-4222-8222-222222222222"
	for _, headPresent := range []bool{false, true} {
		t.Run(strconv.FormatBool(headPresent), func(t *testing.T) {
			ctx := t.Context()
			src := testDB(t)
			seedRecallEvidenceWindow(t, src, thread, 10, "page", "")
			path := filepath.Join(t.TempDir(), "rollout-2026-09-01T10-00-00-"+page[len("codex:"):]+".jsonl")
			_, err := src.Writer().Exec(ctx, `UPDATE sessions SET agent='codex', file_path=? WHERE id=?`, path, thread)
			require.NoError(t, err)
			original := insertVerifiedRecallSelection(t, src, "saved-fact", thread, 10, 11, []string{"tool-a"})
			_, err = src.EnsureExtractGeneration(ctx, ExtractGeneration{Fingerprint: "generation", Model: "model", Segmenter: "turns-v1"})
			require.NoError(t, err)
			_, err = src.UpsertExtractProgress(ctx, ExtractProgressUpsert{
				SessionID: thread, Fingerprint: "generation", ContentDigest: "page-digest", UnitsTotal: 4, StampedAt: time.Now(),
			})
			require.NoError(t, err)
			require.NoError(t, src.AdvanceExtractCursor(ctx, thread, "generation", "page-digest", 2))
			messages := shiftedRecallMessages(t, src, thread, 0)
			_, err = src.Writer().Exec(ctx, "PRAGMA user_version=130")
			require.NoError(t, err)
			dst := testDB(t)
			insertSession(t, dst, page, "project")
			for i := range messages {
				messages[i].SessionID = page
			}
			insertMessages(t, dst, messages...)
			if headPresent {
				seedRecallEvidenceWindow(t, dst, thread, 10, "head", "changed")
			}
			require.NoError(t, dst.CopyRecallEntriesFrom(t.Context(), src.Path()))
			got, err := dst.GetRecallEntry(ctx, "saved-fact")
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, page, got.SourceSessionID)
			assert.True(t, got.ProvenanceOK)
			require.Len(t, got.Evidence, 1)
			assert.Equal(t, page, got.Evidence[0].SessionID)
			assert.Equal(t, original.ContentDigest, got.Evidence[0].ContentDigest)
			progress, found, err := dst.ExtractProgress(ctx, page, "generation")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, 2, progress.UnitCursor)
			_, found, err = dst.ExtractProgress(ctx, thread, "generation")
			require.NoError(t, err)
			assert.False(t, found, "the page cursor must not resume against the head")
		})
	}
}
