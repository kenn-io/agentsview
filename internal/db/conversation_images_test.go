package db

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/assets"
)

func TestConversationImagesExport(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	dir := t.TempDir()
	d.SetAssetsDir(dir)
	png := []byte("\x89PNG\r\n\x1a\nimage data")
	ref, _, err := assets.Put(dir, "image/png", png)
	require.NoError(t, err)
	hash := strings.TrimSuffix(strings.TrimPrefix(ref, "asset://"), ".png")
	missing := strings.Repeat("a", 64)
	svg := []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>")
	sum := sha256.Sum256(svg)
	bad := hex.EncodeToString(sum[:])
	require.NoError(t, os.WriteFile(filepath.Join(dir, bad+".png"), svg, 0o600))
	content := "![image](" + ref + ")\n\n![missing](asset://" + missing + ".png)\n\n![invalid](asset://" + bad + ".png)\n\n```\n![example](asset://" + strings.Repeat("b", 64) + ".png)\n```"
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "chat", Role: "user", Content: content, SourceUUID: "ask"}}))
	want := []ConversationImage{{SHA256: hash, MediaType: "image/png", ByteSize: int64(len(png))}, {SHA256: missing, Unavailable: true}, {SHA256: bad, Unavailable: true}}
	for _, mode := range []string{"stored", "visible"} {
		t.Run(mode, func(t *testing.T) {
			walk, err := d.ExportConversationChanges(ctx, ConversationExportOptions{TextMode: mode})
			require.NoError(t, err)
			require.Len(t, walk.Changes, 1)
			change := walk.Changes[0]
			opts := ConversationMessageOptions{TextMode: mode, DatabaseID: walk.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision, Images: true}
			message, err := d.GetConversationMessage(ctx, opts)
			require.NoError(t, err)
			assert.Equal(t, want, message.Images)
			opts.Images = false
			message, err = d.GetConversationMessage(ctx, opts)
			require.NoError(t, err)
			assert.Nil(t, message.Images)
			stream, err := streamSession(t, d, ConversationSessionOptions{TextMode: mode, SessionID: "chat", Images: true})
			require.NoError(t, err)
			require.Len(t, stream.changes, 1)
			assert.Equal(t, want, stream.changes[0].Images)
		})
	}
	body, media, err := ReadConversationImage(ctx, dir, hash)
	require.NoError(t, err)
	assert.Equal(t, png, body)
	assert.Equal(t, "image/png", media)
}

func TestReadConversationImageRejectsInvalidAssets(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	jpeg := []byte("\xff\xd8\xff\xe0image")
	sum := sha256.Sum256(jpeg)
	hash := hex.EncodeToString(sum[:])
	require.NoError(t, os.WriteFile(filepath.Join(dir, hash+".jpeg"), jpeg, 0o600))
	body, media, err := ReadConversationImage(ctx, dir, hash)
	require.NoError(t, err)
	assert.Equal(t, jpeg, body)
	assert.Equal(t, "image/jpeg", media)
	for _, invalid := range []string{"../escape", strings.Repeat("A", 64)} {
		_, _, err := ReadConversationImage(ctx, dir, invalid)
		require.ErrorContains(t, err, "invalid image reference")
	}
	_, _, err = ReadConversationImage(ctx, dir, strings.Repeat("0", 64))
	require.ErrorIs(t, err, os.ErrNotExist)
	corrupt := strings.Repeat("c", 64)
	require.NoError(t, os.WriteFile(filepath.Join(dir, corrupt+".png"), jpeg, 0o600))
	_, _, err = ReadConversationImage(ctx, dir, corrupt)
	require.Error(t, err)
	outside := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.WriteFile(outside, jpeg, 0o600))
	require.NoError(t, os.Remove(filepath.Join(dir, hash+".jpeg")))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, hash+".jpeg")))
	_, _, err = ReadConversationImage(ctx, dir, hash)
	require.Error(t, err)
	oversized := strings.Repeat("d", 64)
	f, err := os.Create(filepath.Join(dir, oversized+".png"))
	require.NoError(t, err)
	require.NoError(t, f.Truncate(assets.MaxImageBytes+1))
	require.NoError(t, f.Close())
	_, _, err = ReadConversationImage(ctx, dir, oversized)
	require.ErrorContains(t, err, "image asset exceeds")
	assert.NotErrorIs(t, err, os.ErrNotExist)
}

func TestConversationImagesVisiblePromptAttachments(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	dir := t.TempDir()
	d.SetAssetsDir(dir)
	png := []byte("\x89PNG\r\n\x1a\nimage data")
	ref, _, err := assets.Put(dir, "image/png", png)
	require.NoError(t, err)
	inline := []byte("\x89PNG\r\n\x1a\ninline data")
	sum := sha256.Sum256(inline)
	content := "![image](" + ref + ")\n[image unavailable]\n![image](data:image/png;base64," + base64.StdEncoding.EncodeToString(inline) + ")"
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "chat", Role: "user", Content: content, DialogueText: new(""), SourceUUID: "ask"}}))
	walk, err := d.ExportConversationChanges(ctx, ConversationExportOptions{TextMode: "visible"})
	require.NoError(t, err)
	require.Len(t, walk.Changes, 1)
	change := walk.Changes[0]
	message, err := d.GetConversationMessage(ctx, ConversationMessageOptions{TextMode: "visible", DatabaseID: walk.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision, Images: true})
	require.NoError(t, err)
	want := []ConversationImage{{SHA256: strings.TrimSuffix(strings.TrimPrefix(ref, "asset://"), ".png"), MediaType: "image/png", ByteSize: int64(len(png))}, {Unavailable: true}, {SHA256: hex.EncodeToString(sum[:]), Unavailable: true}}
	assert.Equal(t, "no_visible_text", message.Gap)
	assert.Equal(t, want, message.Images)
	encoded, err := json.Marshal(message.Images[1])
	require.NoError(t, err)
	assert.JSONEq(t, `{"unavailable":true}`, string(encoded))
	stream, err := streamSession(t, d, ConversationSessionOptions{TextMode: "visible", SessionID: "chat", Images: true})
	require.NoError(t, err)
	require.Len(t, stream.changes, 1)
	assert.Equal(t, want, stream.changes[0].Images)
}

func TestConversationImagesAssistantMessages(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	dir := t.TempDir()
	d.SetAssetsDir(dir)
	png := []byte("\x89PNG\r\n\x1a\nimage data")
	ref, _, err := assets.Put(dir, "image/png", png)
	require.NoError(t, err)
	want := []ConversationImage{{SHA256: strings.TrimSuffix(strings.TrimPrefix(ref, "asset://"), ".png"), MediaType: "image/png", ByteSize: int64(len(png))}}
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{
		{SessionID: "chat", Role: "assistant", Content: "[image unavailable]\nExplanation", SourceUUID: "first"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "![image](" + ref + ")", SourceUUID: "second"},
	}))
	for _, mode := range []string{"stored", "visible"} {
		t.Run(mode, func(t *testing.T) {
			walk, err := d.ExportConversationChanges(ctx, ConversationExportOptions{TextMode: mode})
			require.NoError(t, err)
			require.Len(t, walk.Changes, 2)
			stream, err := streamSession(t, d, ConversationSessionOptions{TextMode: mode, SessionID: "chat", Images: true})
			require.NoError(t, err)
			require.Len(t, stream.changes, 2)
			for i, expected := range [][]ConversationImage{nil, want} {
				change := walk.Changes[i]
				message, err := d.GetConversationMessage(ctx, ConversationMessageOptions{TextMode: mode, DatabaseID: walk.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision, Images: true})
				require.NoError(t, err)
				assert.Equal(t, expected, message.Images)
				assert.Equal(t, expected, stream.changes[i].Images)
			}
		})
	}
}
