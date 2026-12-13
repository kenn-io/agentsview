package grokfixture

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

const blobPrefix = "agentKv:blob:"

// Store manages a synthetic Grok CLI 2.x session.sqlite fixture.
type Store struct {
	t    *testing.T
	conn *sql.DB
}

// Open creates a synthetic Grok CLI 2.x session.sqlite database and registers
// cleanup on t. When walNoCheckpoint is true, WAL mode is enabled with
// automatic checkpointing disabled so writes stay in session.sqlite-wal.
func Open(t *testing.T, sqlitePath string, walNoCheckpoint bool) *Store {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(sqlitePath), 0o755))
	conn, err := sql.Open("sqlite3", sqlitePath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	if walNoCheckpoint {
		_, err = conn.ExecContext(t.Context(), `PRAGMA journal_mode=WAL`)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `PRAGMA wal_autocheckpoint=0`)
		require.NoError(t, err)
	}
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE IF NOT EXISTS cursorDiskKV (
			key TEXT UNIQUE ON CONFLICT REPLACE,
			value BLOB
		);
		CREATE TABLE IF NOT EXISTS ItemTable (
			key TEXT UNIQUE ON CONFLICT REPLACE,
			value BLOB
		);
	`)
	require.NoError(t, err)
	return &Store{t: t, conn: conn}
}

// Close closes the underlying SQLite connection early.
func (s *Store) Close() {
	s.t.Helper()
	require.NoError(s.t, s.conn.Close())
}

// PutBlob stores a content-addressed blob in cursorDiskKV and returns its SHA-256.
func (s *Store) PutBlob(data []byte) [32]byte {
	s.t.Helper()
	sum := sha256.Sum256(data)
	_, err := s.conn.ExecContext(
		s.t.Context(),
		`INSERT OR REPLACE INTO cursorDiskKV (key, value) VALUES (?, ?)`,
		blobPrefix+hex.EncodeToString(sum[:]), data,
	)
	require.NoError(s.t, err)
	return sum
}

// PutJSON marshals payload as JSON, stores it in cursorDiskKV, and returns its SHA-256.
func (s *Store) PutJSON(payload any) [32]byte {
	s.t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(s.t, err)
	return s.PutBlob(raw)
}

// PutItem writes an agentHost:<name> JSON value into ItemTable.
func (s *Store) PutItem(name string, payload any) {
	s.t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(s.t, err)
	_, err = s.conn.ExecContext(
		s.t.Context(),
		`INSERT OR REPLACE INTO ItemTable (key, value) VALUES (?, ?)`,
		"agentHost:"+name, raw,
	)
	require.NoError(s.t, err)
}

// WriteRoot writes a ConversationStateStructure root blob and updates
// sessionManifest (and turnModel when modelID is non-empty).
func (s *Store) WriteRoot(
	msgBlobs, turnBlobs [][32]byte, modelID string, createdMs int64,
) [32]byte {
	s.t.Helper()
	var rootBytes []byte
	for _, id := range msgBlobs {
		rootBytes = append(rootBytes, PBBytes(1, id[:])...)
	}
	for _, id := range turnBlobs {
		rootBytes = append(rootBytes, PBBytes(8, id[:])...)
	}
	if createdMs > 0 {
		rootBytes = append(rootBytes, PBVarint(26, uint64(createdMs))...)
	}
	rootID := s.PutBlob(rootBytes)
	s.PutItem("sessionManifest", map[string]any{
		"latestRootBlobIdHex": hex.EncodeToString(rootID[:]),
		"createdAtMs":         createdMs,
		"origin":              "cli",
	})
	if modelID != "" {
		s.PutItem("turnModel", map[string]any{"modelId": modelID})
	}
	return rootID
}

// WriteSnapshot writes raw AI-SDK message JSON blobs and points sessionManifest
// at the resulting root blob.
func (s *Store) WriteSnapshot(
	modelID string, createdMs int64, msgJSONs []string,
) [32]byte {
	s.t.Helper()
	msgIDs := make([][32]byte, len(msgJSONs))
	for i, msg := range msgJSONs {
		msgIDs[i] = s.PutBlob([]byte(msg))
	}
	return s.WriteRoot(msgIDs, nil, modelID, createdMs)
}

// PutTurn writes a wrapped AgentConversationTurnStructure blob (field 1 =
// prompt blob ID, field 2 = step blob IDs, field 3 = request ID) and returns
// its SHA-256.
func (s *Store) PutTurn(
	requestID, promptText string, promptMs int64, stepBlobs [][32]byte,
) [32]byte {
	s.t.Helper()
	var promptBytes []byte
	if promptText != "" {
		promptBytes = append(promptBytes, PBBytes(1, []byte(promptText))...)
	}
	if promptMs > 0 {
		promptBytes = append(promptBytes, PBVarint(25, uint64(promptMs))...)
	}
	promptID := s.PutBlob(promptBytes)

	var agentTurn []byte
	agentTurn = append(agentTurn, PBBytes(1, promptID[:])...)
	for _, stepID := range stepBlobs {
		agentTurn = append(agentTurn, PBBytes(2, stepID[:])...)
	}
	if requestID != "" {
		agentTurn = append(agentTurn, PBBytes(3, []byte(requestID))...)
	}
	return s.PutBlob(PBBytes(1, agentTurn))
}

// PutThoughtStep stores a STEP_THINKING (field 3) blob.
func (s *Store) PutThoughtStep(text string, startedMs int64) [32]byte {
	s.t.Helper()
	var inner []byte
	inner = append(inner, PBBytes(1, []byte(text))...)
	if startedMs > 0 {
		inner = append(inner, PBVarint(3, uint64(startedMs))...)
	}
	return s.PutBlob(PBBytes(3, inner))
}

// PutAssistantStep stores a STEP_ASSISTANT (field 1) blob.
func (s *Store) PutAssistantStep(text string, tsMs int64) [32]byte {
	s.t.Helper()
	var inner []byte
	inner = append(inner, PBBytes(1, []byte(text))...)
	if tsMs > 0 {
		inner = append(inner, PBVarint(2, uint64(tsMs))...)
	}
	return s.PutBlob(PBBytes(1, inner))
}

// PutToolStep stores a STEP_TOOL (field 2) blob.
func (s *Store) PutToolStep(callID string, startedMs, doneMs int64) [32]byte {
	s.t.Helper()
	var inner []byte
	inner = append(inner, PBBytes(57, []byte(callID))...)
	if startedMs > 0 {
		inner = append(inner, PBVarint(59, uint64(startedMs))...)
	}
	if doneMs > 0 {
		inner = append(inner, PBVarint(60, uint64(doneMs))...)
	}
	return s.PutBlob(PBBytes(2, inner))
}

// PBBytes encodes a length-delimited protobuf field.
func PBBytes(fieldNum int, data []byte) []byte {
	var out []byte
	out = appendVarint(out, uint64(fieldNum<<3)|2)
	out = appendVarint(out, uint64(len(data)))
	out = append(out, data...)
	return out
}

// PBVarint encodes a varint protobuf field.
func PBVarint(fieldNum int, val uint64) []byte {
	var out []byte
	out = appendVarint(out, uint64(fieldNum<<3))
	out = appendVarint(out, val)
	return out
}

func appendVarint(dst []byte, v uint64) []byte {
	var buf [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(buf[:], v)
	return append(dst, buf[:n]...)
}
