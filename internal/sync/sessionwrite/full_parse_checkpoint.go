package sessionwrite

import (
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

const CodexCheckpointVersion = 1

// codexHashStateDigest finalizes a resumable SHA-256 state into its digest.
func codexHashStateDigest(state []byte) (string, error) {
	h := sha256.New()
	unmarshaler, ok := h.(encoding.BinaryUnmarshaler)
	if !ok {
		return "", errors.New("sha256 does not support state restore")
	}
	if err := unmarshaler.UnmarshalBinary(state); err != nil {
		return "", fmt.Errorf("restoring hash state: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// buildCodexFullParseCheckpoint assembles the checkpoint row and blob
// payload for a just-parsed full snapshot from the pending write's
// captured state. It returns nil when the write carries no usable resume
// payload (the parse did not end at a safe boundary).
func (w *Writer) buildCodexFullParseCheckpoint(
	path string, pw PendingWrite,
) (*db.ParserCheckpoint, *db.ParserCheckpointBlobs, error) {
	if len(pw.Checkpoint) == 0 || len(pw.CheckpointHashState) == 0 ||
		pw.CheckpointAnchorDigest == "" {
		return nil, nil, nil
	}
	hash, err := codexHashStateDigest(pw.CheckpointHashState)
	if err != nil {
		return nil, nil, err
	}
	// Identity comes from the parse snapshot, never from a later path
	// stat: the cursor, hash state, and anchor describe the bytes the
	// parser read, and pairing them with a fresher stat could bless a
	// concurrent rewrite as the parsed content.
	cp := &db.ParserCheckpoint{
		SessionID:        pw.Sess.ID,
		Agent:            string(pw.Sess.Agent),
		FilePath:         w.EffectiveSourcePath(path),
		FileInode:        uint64(pw.Sess.File.Inode),
		FileDevice:       uint64(pw.Sess.File.Device),
		FileMTime:        pw.Sess.File.Mtime,
		FileChangeTime:   pw.Sess.File.ChangeTime,
		Offset:           pw.Sess.File.Size,
		TailAnchorDigest: pw.CheckpointAnchorDigest,
		Hash:             hash,
		NextOrdinal:      pw.Sess.MessageCount,
		Version:          CodexCheckpointVersion,
	}
	return cp, &db.ParserCheckpointBlobs{
		SessionID: pw.Sess.ID,
		Cursor:    pw.Checkpoint,
		HashState: pw.CheckpointHashState,
	}, nil
}
