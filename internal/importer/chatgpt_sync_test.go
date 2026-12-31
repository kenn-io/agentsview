package importer

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/webchat"
	"go.kenn.io/agentsview/internal/testjsonl"
)

const chatGPTSyncID = "22222222-2222-4222-8222-222222222222"

func init() {
	// Tests use fake fetches; the real pacing would only slow them down.
	chatGPTDetailGap = 0
}

func chatGPTSyncDetail(updated float64, extraTurn bool, firstQuestion string) string {
	chain := []chatGPTNodeSpec{{"user", "text", firstQuestion}, {"assistant", "text", "Answer"}}
	if extraTurn {
		chain = append(chain, chatGPTNodeSpec{"user", "text", "Follow up"}, chatGPTNodeSpec{"assistant", "text", "Second answer"})
	}
	body := strings.TrimSuffix(strings.TrimPrefix(chatGPTChainConvID(chatGPTSyncID, chain...), "["), "]")
	return strings.Replace(body, `"update_time":1706745710.0`, fmt.Sprintf(`"update_time":%g`, updated), 1)
}

func TestChatGPTRecoverToolRequests(t *testing.T) {
	t.Parallel()
	const id = "chatgpt:" + chatGPTSyncID
	old := chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Plan lunch"},
		chatGPTNodeSpec{"assistant", "code", `{\"query\":\"lunch\"}`},
		chatGPTNodeSpec{"assistant", "text", "User is vegetarian."},
		chatGPTNodeSpec{"assistant", "text", "Done."},
	)
	detail := strings.Replace(old, `"content":{"content_type":"code"`, `"recipient":"web","content":{"content_type":"code"`, 1)
	detail = strings.Replace(detail, `"content":{"content_type":"text","parts":["User`, `"recipient":"bio","content":{"content_type":"text","parts":["User`, 1)
	for _, mode := range []string{"import", "sync"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newChatGPTReplaceFixture(t, old)
			ctx := t.Context()
			if mode == "import" {
				f.write(t, detail)
				assert.Equal(t, 1, f.importWith(t, f.d).Updated)
			} else {
				session, err := f.d.GetSessionFull(ctx, id)
				require.NoError(t, err)
				require.NoError(t, f.d.UpsertProviderStatHash(ctx, parser.AgentChatGPT, id, browserFreshness("1706745710000:attachments", session)))
				details := 0
				_, err = syncChatGPT(ctx, f.d, chatGPTSyncFetch(t, "1706745710", strings.Trim(detail, "[]"), &details), BrowserSyncOptions{}, nil)
				require.NoError(t, err)
			}
			rows, err := f.d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Equal(t, []string{"Plan lunch", "", "", "Done."}, messageContents(rows))
			require.Len(t, rows[1].ToolCalls, 1)
			assert.Equal(t, "web", rows[1].ToolCalls[0].ToolName)
			assert.JSONEq(t, `{"query":"lunch"}`, rows[1].ToolCalls[0].InputJSON)
			require.Len(t, rows[2].ToolCalls, 1)
			assert.Equal(t, "bio", rows[2].ToolCalls[0].ToolName)
			assert.JSONEq(t, `{"text":"User is vegetarian."}`, rows[2].ToolCalls[0].InputJSON)
		})
	}
}

func TestChatGPTTranscriptsKeepsArchivedRequest(t *testing.T) {
	t.Parallel()
	checkChatGPTArchivedRequest(t, config.ArchiveContentTranscripts, 0)
}

func TestChatGPTToolPayloadRetentionKeepsArchivedRequest(t *testing.T) {
	t.Parallel()
	checkChatGPTArchivedRequest(t, config.ArchiveContentFull, 30)
}

func checkChatGPTArchivedRequest(t *testing.T, policy config.ArchiveContent, days int) {
	t.Helper()
	const id = "chatgpt:" + chatGPTSyncID
	for _, tc := range []struct {
		name, recipient, input string
		calls                  int
		// results follow the request in both the old and the new chat.
		results []chatGPTNodeSpec
		// archivedCall is a call the archived row already had.
		archivedCall []chatGPTNodeSpec
	}{
		{name: "canvas", recipient: "canmore.create_textdoc", input: `{\"content\":\"essay\"}`},
		{
			name: "python", recipient: "python", input: "print(42)", calls: 1,
			archivedCall: []chatGPTNodeSpec{{"tool", "code", "print(42)"}},
		},
		{
			name: "image", recipient: "dalle", input: "Draw a cat",
			results: []chatGPTNodeSpec{{"tool", "multimodal_text", "image"}},
		},
	} {
		request := []chatGPTNodeSpec{{"user", "text", "Go"}, {"assistant", "code", tc.input}}
		conv := func(extra []chatGPTNodeSpec) string {
			body := chatGPTChainConvID(chatGPTSyncID, slices.Concat(request, tc.results, extra)...)
			return strings.Replace(body, `"text":"image"`,
				`"parts":[{"content_type":"image_asset_pointer","asset_pointer":"file-service://cat"}]`, 1)
		}
		detail := strings.Replace(conv(nil), `"content":{"content_type":"code"`,
			`"recipient":"`+tc.recipient+`","content":{"content_type":"code"`, 1)
		for _, mode := range []string{"import", "sync"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				f := newChatGPTReplaceFixture(t, conv(tc.archivedCall))
				f.d.SetArchiveContent(policy)
				f.d.ToolPayloadRetentionDays = days
				before, err := f.d.GetAllMessages(t.Context(), id)
				require.NoError(t, err)
				require.Len(t, before, 2)
				require.Len(t, before[1].ToolCalls, tc.calls)
				if mode == "import" {
					f.write(t, detail)
					assert.Zero(t, f.importWith(t, f.d).Errors)
				} else {
					details := 0
					stats, err := syncChatGPT(t.Context(), f.d, chatGPTSyncFetch(t, "1706745710", strings.Trim(detail, "[]"), &details), BrowserSyncOptions{}, nil)
					require.NoError(t, err)
					assert.Zero(t, stats.Errors)
				}
				rows, err := f.d.GetAllMessages(t.Context(), id)
				require.NoError(t, err)
				require.Len(t, rows, 2)
				assert.Equal(t, before[1].Content, rows[1].Content)
				assert.Len(t, rows[1].ToolCalls, tc.calls)
			})
		}
	}
}

// A request that grew since it was archived as text keeps the newer text.
func TestChatGPTTranscriptsExtendsGrownRequest(t *testing.T) {
	t.Parallel()
	const id = "chatgpt:" + chatGPTSyncID
	old := chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Lunch"},
		chatGPTNodeSpec{"assistant", "text", "User is"},
	)
	grown := strings.Replace(old, `"content":{"content_type":"text","parts":["User is"`,
		`"recipient":"bio","content":{"content_type":"text","parts":["User is vegetarian."`, 1)
	for _, mode := range []string{"import", "sync"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newChatGPTReplaceFixture(t, old)
			f.d.SetArchiveContent(config.ArchiveContentTranscripts)
			if mode == "import" {
				f.write(t, grown)
				assert.Zero(t, f.importWith(t, f.d).Errors)
			} else {
				details := 0
				stats, err := syncChatGPT(t.Context(), f.d, chatGPTSyncFetch(t, "1706745710", strings.Trim(grown, "[]"), &details), BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				assert.Zero(t, stats.Errors)
			}
			rows, err := f.d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, []string{"Lunch", "User is vegetarian."}, messageContents(rows))
			assert.Equal(t, len(rows[1].Content), rows[1].ContentLength)
			assert.Empty(t, rows[1].ToolCalls)
		})
	}
}

// A request archived before markup was converted no longer matches the export,
// and its stored text is the only copy under the transcripts policy.
func TestChatGPTTranscriptsKeepsArchivedMarkupRequest(t *testing.T) {
	t.Parallel()
	const id = "chatgpt:" + chatGPTSyncID
	const markup = `User likes <Entity category="software" value="Example Synth"/>.`
	old := chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Remember"},
		chatGPTNodeSpec{"assistant", "text", strings.ReplaceAll(markup, `"`, `\"`)},
	)
	detail := strings.Replace(old, `"content":{"content_type":"text","parts":["User`,
		`"recipient":"bio","content":{"content_type":"text","parts":["User`, 1)
	for _, mode := range []string{"import", "sync"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newChatGPTReplaceFixture(t, old)
			f.d.SetArchiveContent(config.ArchiveContentTranscripts)
			// Store the reply as the earlier parser did, markup included.
			require.NoError(t, f.d.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(),
					"UPDATE messages SET content = ?, content_length = ? WHERE session_id = ? AND role = 'assistant'",
					markup, len(markup), id)
				return err
			}))
			if mode == "import" {
				f.write(t, detail)
				assert.Zero(t, f.importWith(t, f.d).Errors)
			} else {
				details := 0
				stats, err := syncChatGPT(t.Context(), f.d, chatGPTSyncFetch(t, "1706745710", strings.Trim(detail, "[]"), &details), BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				assert.Zero(t, stats.Errors)
			}
			rows, err := f.d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, []string{"Remember", markup}, messageContents(rows))
			assert.Empty(t, rows[1].ToolCalls)
		})
	}
}

func TestChatGPTTranscriptsExtendsGrownReplyWithCode(t *testing.T) {
	t.Parallel()
	const id = "chatgpt:" + chatGPTSyncID
	old := chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Cats"},
		chatGPTNodeSpec{"assistant", "text", "Looking"},
	)
	grown := chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Cats"},
		chatGPTNodeSpec{"assistant", "text", "Looking now"},
		chatGPTNodeSpec{"tool", "code", "print(42)"},
	)
	// An export re-import never adds calls to a reply; sync does.
	for mode, calls := range map[string]int{"import": 0, "sync": 1} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newChatGPTReplaceFixture(t, old)
			f.d.SetArchiveContent(config.ArchiveContentTranscripts)
			if mode == "import" {
				f.write(t, grown)
				assert.Zero(t, f.importWith(t, f.d).Errors)
			} else {
				details := 0
				stats, err := syncChatGPT(t.Context(), f.d, chatGPTSyncFetch(t, "1706745710", strings.Trim(grown, "[]"), &details), BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				assert.Zero(t, stats.Errors)
			}
			rows, err := f.d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, []string{"Cats", "Looking now"}, messageContents(rows))
			assert.Len(t, rows[1].ToolCalls, calls)
		})
	}
}

func TestChatGPTRecoverAttachments(t *testing.T) {
	const id = "chatgpt:" + chatGPTSyncID
	old := chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", ""},
		chatGPTNodeSpec{"assistant", "text", "Reply"},
		chatGPTNodeSpec{"user", "text", "Compare"},
	)
	detail := strings.ReplaceAll(old, `"metadata":{}`, `"metadata":{"attachments":[
 {"name":"contract.pdf","mime_type":"application/pdf"},
 {"name":"scan.png","mime_type":"image/png"},
 {"name":"photo.png","mimeType":"image/png"},
 {"name":"  "},{"name":"prices.xlsx"}]}`)
	const files = "[Attachment: contract.pdf]\n[Attachment: prices.xlsx]"
	for _, mode := range []string{"import", "sync"} {
		t.Run(mode, func(t *testing.T) {
			f := newChatGPTReplaceFixture(t, old)
			if mode == "import" {
				f.write(t, detail)
				assert.Equal(t, 1, f.importWith(t, f.d).Updated)
			} else {
				session, err := f.d.GetSessionFull(t.Context(), id)
				require.NoError(t, err)
				require.NoError(t, f.d.UpsertProviderStatHash(t.Context(), parser.AgentChatGPT, id, browserFreshness("1706745710000:voice", session)))
				details := 0
				stats, err := syncChatGPT(t.Context(), f.d, chatGPTSyncFetch(t, "1706745710", strings.Trim(detail, "[]"), &details), BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				assert.Equal(t, 1, stats.Updated)
			}
			rows, err := f.d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, []string{files, "Reply", "Compare\n" + files}, messageContents(rows))
		})
	}
}

func TestChatGPTRecoverBlankVoiceChat(t *testing.T) {
	const id = "chatgpt:" + chatGPTSyncID
	blank := chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Typed"},
		chatGPTNodeSpec{"assistant", "text", "Reply"},
		chatGPTNodeSpec{"user", "user_editable_context", ""},
		chatGPTNodeSpec{"user", "multimodal_text", ""},
	)
	detail := chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Typed"},
		chatGPTNodeSpec{"assistant", "text", "Reply"},
		chatGPTNodeSpec{"user", "user_editable_context", ""},
		chatGPTNodeSpec{"user", "multimodal_text", "Question"},
		chatGPTNodeSpec{"assistant", "multimodal_text", "Answer"},
	)
	voice := strings.NewReplacer(
		`"text":"Question"`, `"parts":[{"content_type":"audio_transcription","text":"Question","direction":"in"}]`,
		`"text":"Answer"`, `"parts":[{"content_type":"audio_transcription","text":"Answer","direction":"out"}]`,
		`"update_time":1706745710.0`, `"update_time":1`,
	).Replace(strings.Trim(detail, "[]"))

	for _, mode := range []string{"import", "sync"} {
		t.Run(mode, func(t *testing.T) {
			f := newChatGPTReplaceFixture(t, blank)
			if mode == "import" {
				f.write(t, "["+voice+"]")
				assert.Equal(t, 1, f.importWith(t, f.d).Updated)
			} else {
				session, err := f.d.GetSessionFull(t.Context(), id)
				require.NoError(t, err)
				require.NoError(t, f.d.UpsertProviderStatHash(t.Context(), parser.AgentChatGPT, id, browserFreshness("1000", session)))
				details := 0
				stats, err := syncChatGPT(t.Context(), f.d, chatGPTSyncFetch(t, "1", voice, &details), BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				assert.Equal(t, 1, stats.Updated)
			}
			rows, err := f.d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, []string{"Typed", "Reply", "", "Question", "Answer"}, messageContents(rows))
		})
	}
}

// chatGPTVoiceConv renders chat "cg-1", with each multimodal_text node
// holding its text as a voice transcript.
func chatGPTVoiceConv(chain ...chatGPTNodeSpec) string {
	conv := chatGPTChainConvID("cg-1", chain...)
	for _, n := range chain {
		if n.contentType == "multimodal_text" {
			conv = strings.Replace(conv, `"multimodal_text","text":"`+n.text+`"`,
				`"multimodal_text","parts":[{"content_type":"audio_transcription","text":"`+n.text+`"}]`, 1)
		}
	}
	return conv
}

// An earlier parser skipped transcripts, so archiving the export with its
// transcripts hidden reproduces what that parser saved.
func TestImportChatGPTRecoverVoiceRows(t *testing.T) {
	const id = "chatgpt:cg-1"
	const markup = `Use <Entity category=\"software\" value=\"Example Synth\"/> now.`
	question := chatGPTNodeSpec{"user", "multimodal_text", "Question"}
	answer := chatGPTNodeSpec{"assistant", "multimodal_text", "Answer"}

	for _, tc := range []struct {
		name  string
		chain []chatGPTNodeSpec
		// older rewrites the archived typed reply in an earlier format.
		older string
		want  []string
	}{
		{name: "no reply", chain: []chatGPTNodeSpec{question}, want: []string{"Question"}},
		{
			name:  "typed reply",
			chain: []chatGPTNodeSpec{question, {"assistant", "text", "Reply"}},
			want:  []string{"Question", "Reply"},
		},
		{
			name:  "voice reply using a tool",
			chain: []chatGPTNodeSpec{question, answer, {"tool", "code", "print(1)"}},
			want:  []string{"Question", "Answer"},
		},
		{
			name:  "earlier reply saved with markup",
			chain: []chatGPTNodeSpec{{"user", "text", "Typed"}, {"assistant", "text", markup}, question, answer},
			older: `Use <Entity category="software" value="Example Synth"/> now.`,
			want:  []string{"Typed", "Use Example Synth now.", "Question", "Answer"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			voice := chatGPTVoiceConv(tc.chain...)
			f := newChatGPTReplaceFixture(t, strings.ReplaceAll(voice, "audio_transcription", "unread"))
			if tc.older != "" {
				storeOlderParse(t, f.d, tc.older)
			}
			f.write(t, voice)
			stats := f.importWith(t, f.d)
			assert.Empty(t, stats.Refusals)
			assert.Equal(t, 1, stats.Updated)
			rows, err := f.d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, tc.want, messageContents(rows))
		})
	}
}

// The recovered reply moves the photo and the typed reply down one row.
func TestChatGPTRecoverVoiceKeepsImageAndModel(t *testing.T) {
	const id = "chatgpt:" + chatGPTSyncID
	const image = "file_0000000000000000000000000000abcd"
	voice := strings.NewReplacer(
		`"multimodal_text","text":"Question"`, `"multimodal_text","parts":[{"content_type":"audio_transcription","text":"Question"}]`,
		`"multimodal_text","text":"Answer"`, `"multimodal_text","parts":[{"content_type":"audio_transcription","text":"Answer"}]`,
		`"content_type":"text","parts":["Photo"]`, `"content_type":"multimodal_text","parts":["Photo",{"content_type":"image_asset_pointer","asset_pointer":"sediment://`+image+`"}]`,
	).Replace(chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "multimodal_text", "Question"},
		chatGPTNodeSpec{"assistant", "multimodal_text", "Answer"},
		chatGPTNodeSpec{"user", "text", "Photo"},
		chatGPTNodeSpec{"assistant", "text", "Nice"},
	))
	for _, mode := range []string{"import", "sync"} {
		t.Run(mode, func(t *testing.T) {
			f := newChatGPTReplaceFixture(t, "[]")
			f.d.SetToolResultImages(config.ToolResultImagesKeep)
			photo := filepath.Join(f.dir, image+".dat")
			require.NoError(t, os.WriteFile(photo, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), 0o644))
			old := strings.ReplaceAll(voice, "audio_transcription", "unread")
			head, tail, _ := strings.CutLast(old, `"metadata":{}`)
			f.write(t, head+`"metadata":{"model_slug":"gpt-4o"}`+tail)
			require.Equal(t, 1, f.importWith(t, f.d).Imported)
			before, err := f.d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, before, 3)
			require.Contains(t, before[1].Content, "asset://")
			require.Equal(t, "gpt-4o", before[2].Model)

			require.NoError(t, os.Remove(photo))
			if mode == "import" {
				f.write(t, voice)
				stats := f.importWith(t, f.d)
				assert.Empty(t, stats.Refusals)
				assert.Equal(t, 1, stats.Updated)
			} else {
				details := 0
				_, err := syncChatGPT(t.Context(), f.d, chatGPTSyncFetch(t, "1706745710", strings.Trim(voice, "[]"), &details), BrowserSyncOptions{}, nil)
				require.NoError(t, err)
			}
			after, err := f.d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, []string{"Question", "Answer", before[1].Content, "Nice"}, messageContents(after))
			assert.Equal(t, "gpt-4o", after[3].Model)
		})
	}
}

func TestChatGPTRecoverVoiceKeepsImageAfterSpeech(t *testing.T) {
	const id = "chatgpt:" + chatGPTSyncID
	const image = "file_0000000000000000000000000000abcd"
	voice := strings.Replace(chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Photo"},
		chatGPTNodeSpec{"assistant", "text", "Nice"},
	), `"content_type":"text","parts":["Photo"]`,
		`"content_type":"multimodal_text","parts":[{"content_type":"audio_transcription","text":"Look at this"},{"content_type":"image_asset_pointer","asset_pointer":"sediment://`+image+`"}]`, 1)
	for _, mode := range []string{"import", "sync"} {
		t.Run(mode, func(t *testing.T) {
			f := newChatGPTReplaceFixture(t, "[]")
			f.d.SetToolResultImages(config.ToolResultImagesKeep)
			photo := filepath.Join(f.dir, image+".dat")
			require.NoError(t, os.WriteFile(photo, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), 0o644))
			f.write(t, strings.ReplaceAll(voice, "audio_transcription", "unread"))
			require.Equal(t, 1, f.importWith(t, f.d).Imported)
			before, err := f.d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, before, 2)
			link := chatGPTImageLink.FindString(before[0].Content)
			require.NotEmpty(t, link)

			require.NoError(t, os.Remove(photo))
			if mode == "import" {
				f.write(t, voice)
				stats := f.importWith(t, f.d)
				assert.Empty(t, stats.Refusals)
				assert.Equal(t, 1, stats.Updated)
			} else {
				details := 0
				_, err := syncChatGPT(t.Context(), f.d, chatGPTSyncFetch(t, "1706745710", strings.Trim(voice, "[]"), &details), BrowserSyncOptions{}, nil)
				require.NoError(t, err)
			}
			after, err := f.d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, after, 2)
			assert.Contains(t, after[0].Content, "Look at this")
			assert.Contains(t, after[0].Content, link)
			assert.NotContains(t, after[0].Content, "[image unavailable]")

			details := 0
			_, err = syncChatGPT(t.Context(), f.d, chatGPTSyncFetch(t, "1706745720", strings.Trim(voice, "[]"), &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			require.Equal(t, 1, details)
			again, err := f.d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, messageContents(after), messageContents(again), "a later sync keeps the recovered image")
		})
	}
}

func TestImportChatGPTRecoverVoiceKeepsCodeResultInTrash(t *testing.T) {
	const id = "chatgpt:cg-1"
	chain := []chatGPTNodeSpec{
		{"user", "multimodal_text", "Run print(42)"},
		{"assistant", "text", "Running it."},
		{"tool", "code", "print(42)"},
	}
	old := chatGPTVoiceConv(append(chain, chatGPTNodeSpec{"tool", "execution_output", "42"})...)
	f := newChatGPTReplaceFixture(t, strings.ReplaceAll(old, "audio_transcription", "unread"))
	f.write(t, chatGPTVoiceConv(chain...))
	require.Equal(t, 1, f.importWith(t, f.d).Updated)
	copies := replacedCopies(t, f.d, id)
	require.Len(t, copies, 1)
	rows, err := f.d.GetAllMessages(t.Context(), copies[0].ID)
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	reply := rows[len(rows)-1]
	require.Len(t, reply.ToolCalls, 1)
	assert.Equal(t, "```\n42\n```", reply.ToolCalls[0].ResultContent)
}

func TestImportChatGPTRefusesRewriteOfBlankPrompt(t *testing.T) {
	const id = "chatgpt:cg-1"
	f := newChatGPTReplaceFixture(t, chatGPTChainConvID("cg-1",
		chatGPTNodeSpec{"user", "text", ""},
		chatGPTNodeSpec{"assistant", "text", "Reply"},
	))
	f.write(t, chatGPTChainConvID("cg-1",
		chatGPTNodeSpec{"user", "text", "Different"},
		chatGPTNodeSpec{"assistant", "text", "Reply"},
		chatGPTNodeSpec{"user", "text", "Another"},
		chatGPTNodeSpec{"assistant", "text", "Exchange"},
	))
	stats := f.importWith(t, f.d)
	assert.Len(t, stats.Refusals, 1)
	assert.Zero(t, stats.Updated)
	rows, err := f.d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, []string{"", "Reply"}, messageContents(rows))
}

func TestSyncChatGPTAppendFreshnessAndBranchChanges(t *testing.T) {
	d := testDB(t)
	detail := chatGPTSyncDetail(1, false, "Question")
	details := 0
	syncWith := func(updated float64, body string) ImportStats {
		t.Helper()
		stats, err := syncChatGPT(t.Context(), d, func(_ context.Context, path string) (BrowserResponse, error) {
			switch path {
			case chatGPTRequest(chatGPTListRequest, "", 0, true):
				return BrowserResponse{Status: 200, Body: []byte(`{"items":[],"total":0}`)}, nil
			case chatGPTRequest(chatGPTListRequest, "", 0, false):
				return BrowserResponse{Status: 200, Body: []byte(fmt.Sprintf(`{"items":[{"id":%q,"update_time":%g}],"total":1}`, chatGPTSyncID, updated))}, nil
			case chatGPTRequest(chatGPTDetailRequest, chatGPTSyncID, 0, false):
				details++
				return BrowserResponse{Status: 200, Body: []byte(body)}, nil
			default:
				require.Failf(t, "unexpected ChatGPT request path", "%s", path)
				return BrowserResponse{}, nil
			}
		}, BrowserSyncOptions{}, nil)
		require.NoError(t, err)
		return stats
	}

	stats := syncWith(1, detail)
	assert.Equal(t, 1, stats.Imported)
	assert.Zero(t, stats.Errors)
	messages, err := d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, []string{"Question", "Answer"}, messageContents(messages))
	assert.Equal(t, "m-n1", messages[0].SourceUUID, "a first import stores source identities")

	stats = syncWith(1, detail)
	assert.Equal(t, 1, stats.Skipped)
	assert.Equal(t, 1, details, "freshness should skip the detail request")

	detail = chatGPTSyncDetail(2, true, "Question")
	stats = syncWith(2, detail)
	assert.Equal(t, 1, stats.Updated)
	assert.Zero(t, stats.Errors)
	messages, err = d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
	require.NoError(t, err)
	assert.Equal(t, []string{"Question", "Answer", "Follow up", "Second answer"}, messageContents(messages))
	assert.Empty(t, replacedCopies(t, d, "chatgpt:"+chatGPTSyncID), "appending makes no copy")

	stats = syncWith(3, chatGPTSyncDetail(3, true, "Rewritten question"))
	assert.Equal(t, 1, stats.Updated)
	assert.Zero(t, stats.Errors)
	assert.Empty(t, stats.Refusals)
	messages, err = d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
	require.NoError(t, err)
	assert.Equal(t, []string{"Rewritten question", "Answer", "Follow up", "Second answer"}, messageContents(messages))
	copies := replacedCopies(t, d, "chatgpt:"+chatGPTSyncID)
	require.Len(t, copies, 1)
	saved, err := d.GetAllMessages(t.Context(), copies[0].ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"Question", "Answer", "Follow up", "Second answer"}, messageContents(saved))
	assert.Equal(t, 3, details)
	stats = syncWith(3, chatGPTSyncDetail(3, true, "Rewritten question"))
	assert.Equal(t, 1, stats.Skipped)
	assert.Equal(t, 3, details)
	assert.Len(t, replacedCopies(t, d, "chatgpt:"+chatGPTSyncID), 1, "re-syncing the same edit makes no further copy")
	stats = syncWith(4, chatGPTSyncDetail(4, false, "Rewritten question"))
	assert.Equal(t, 1, stats.Updated)
	assert.Zero(t, stats.Errors)
	stats = syncWith(4, chatGPTSyncDetail(4, false, "Rewritten question"))
	assert.Equal(t, 1, stats.Skipped)
	assert.Equal(t, 4, details)
	messages, err = d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
	require.NoError(t, err)
	assert.Equal(t, []string{"Rewritten question", "Answer"}, messageContents(messages))
	copies = replacedCopies(t, d, "chatgpt:"+chatGPTSyncID)
	require.Len(t, copies, 2, "each replacement keeps its previous version")
	var savedContents [][]string
	for _, replaced := range copies {
		saved, err := d.GetAllMessages(t.Context(), replaced.ID)
		require.NoError(t, err)
		savedContents = append(savedContents, messageContents(saved))
	}
	assert.ElementsMatch(t, [][]string{
		{"Question", "Answer", "Follow up", "Second answer"},
		{"Rewritten question", "Answer", "Follow up", "Second answer"},
	}, savedContents)
}

func TestSyncChatGPTMissingCreateTime(t *testing.T) {
	for _, tc := range []struct {
		name          string
		zipImport     bool
		undatedSystem bool
		wantStart     string
	}{
		{name: "preserve ZIP start", zipImport: true, wantStart: "2024-01-31T00:00:00Z"},
		{name: "use first message", wantStart: "2024-02-01T00:00:00Z"},
		{name: "skip undated system message", undatedSystem: true, wantStart: "2024-02-01T00:00:10Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			if tc.zipImport {
				dir := t.TempDir()
				body := strings.Replace(chatGPTSyncDetail(1706745710, false, "Question"), `"create_time":1706745600.0`, `"create_time":1706659200.0`, 1)
				require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations.json"), []byte("["+body+"]"), 0o600))
				stats, err := ImportChatGPT(t.Context(), d, dir, t.TempDir(), nil)
				require.NoError(t, err)
				require.Equal(t, 1, stats.Imported)
				stored, err := d.GetSessionFull(t.Context(), "chatgpt:"+chatGPTSyncID)
				require.NoError(t, err)
				require.NotNil(t, stored)
				require.Equal(t, new(tc.wantStart), stored.StartedAt)
			}
			detail := strings.Replace(chatGPTSyncDetail(1706745711, false, "Question"), `"create_time":1706745600.0`, `"create_time":null`, 1)
			if tc.undatedSystem {
				detail = strings.TrimSuffix(strings.TrimPrefix(chatGPTChainConvID(chatGPTSyncID,
					chatGPTNodeSpec{"system", "text", "Instructions"},
					chatGPTNodeSpec{"user", "text", "Question"},
					chatGPTNodeSpec{"assistant", "text", "Answer"},
				), "["), "]")
				detail = strings.Replace(detail, `"create_time":1706745600.0`, `"create_time":null`, 1)
				detail = strings.Replace(detail, `"create_time":1.7067456e+09,`, "", 1)
			}
			details := 0
			stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745711", detail, &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Zero(t, stats.Errors)
			assert.Equal(t, 1, details)
			stored, err := d.GetSessionFull(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.NotNil(t, stored.StartedAt)
			assert.Equal(t, tc.wantStart, *stored.StartedAt)
		})
	}
}

func TestSyncChatGPTUsageArchiveShorterBranchKeepsTrashedCopy(t *testing.T) {
	for _, trailingAssistant := range []bool{true, false} {
		t.Run(fmt.Sprintf("trailingAssistant=%t", trailingAssistant), func(t *testing.T) {
			d := testDB(t)
			d.SetArchiveContent(config.ArchiveContentUsage)
			details := 0
			detail := chatGPTSyncDetail(1, true, "Question")
			wantPreviousCount := 4
			if !trailingAssistant {
				detail = strings.TrimSuffix(strings.TrimPrefix(chatGPTChainConvID(chatGPTSyncID,
					chatGPTNodeSpec{"user", "text", "Question"},
					chatGPTNodeSpec{"assistant", "text", "Answer"},
					chatGPTNodeSpec{"user", "text", "Follow up"},
				), "["), "]")
				wantPreviousCount = 3
			}
			stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1", detail, &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			require.Equal(t, ImportStats{Imported: 1}, stats)
			id := "chatgpt:" + chatGPTSyncID
			assert.Empty(t, replacedCopies(t, d, id))

			stats, err = syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "2", chatGPTSyncDetail(2, false, "Question"), &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, ImportStats{Updated: 1}, stats)
			copies := replacedCopies(t, d, id)
			require.Len(t, copies, 1)
			assert.True(t, d.IsSessionTrashed(t.Context(), copies[0].ID))
			assert.Equal(t, wantPreviousCount, copies[0].MessageCount)
			assert.Equal(t, 2, copies[0].UserMessageCount)
			session, err := d.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, 2, session.MessageCount)
			assert.Equal(t, 1, session.UserMessageCount)
		})
	}
}

func TestSyncChatGPTUsageArchiveShorterBranchRefreshesMetadata(t *testing.T) {
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentUsage)
	details := 0
	detail := strings.TrimSuffix(strings.TrimPrefix(chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Question"},
		chatGPTNodeSpec{"assistant", "text", "Answer"},
		chatGPTNodeSpec{"user", "text", "Follow up"},
	), "["), "]")
	stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745710", detail, &details), BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	require.Equal(t, ImportStats{Imported: 1}, stats)
	session, err := d.GetSessionFull(t.Context(), "chatgpt:"+chatGPTSyncID)
	require.NoError(t, err)
	require.NotNil(t, session)
	require.Equal(t, 3, session.MessageCount)
	require.Equal(t, 2, session.UserMessageCount)
	before, err := d.GetAllMessages(t.Context(), session.ID)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Empty(t, before[0].Model)
	preventChatGPTMessageIDReuse(t, d)

	detail = strings.ReplaceAll(chatGPTSyncDetail(1706745711, false, "Question"), `"metadata":{}`, `"metadata":{"model_slug":"gpt-4o"}`)
	fetch := chatGPTSyncFetch(t, "1706745711", detail, &details)
	stats, err = syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Updated: 1}, stats)
	session, err = d.GetSessionFull(t.Context(), session.ID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 2, session.MessageCount)
	assert.Equal(t, 1, session.UserMessageCount)
	require.NotNil(t, session.EndedAt)
	assert.Equal(t, "2024-02-01T00:01:51Z", *session.EndedAt)
	after, err := d.GetAllMessages(t.Context(), session.ID)
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, "gpt-4o", after[0].Model)
	before[0].Model = "gpt-4o"
	before[0].ID = after[0].ID
	assert.Equal(t, before, after)
	assert.Len(t, replacedCopies(t, d, session.ID), 1)
	stats, err = syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Skipped: 1}, stats)
	assert.Equal(t, 2, details)
}

// Appending a reply under usage-only storage keeps the retained rows in place,
// so an assistant-message pin survives and no Trash copy is made.
func TestSyncChatGPTUsageArchiveAppendKeepsAssistantPin(t *testing.T) {
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentUsage)
	details := 0
	_, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1", chatGPTSyncDetail(1, false, "Question"), &details), BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	id := "chatgpt:" + chatGPTSyncID
	before, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, before, 1, "usage-only storage keeps only the assistant row")
	preventChatGPTMessageIDReuse(t, d)
	_, err = d.PinMessage(t.Context(), id, before[0].ID, nil)
	require.NoError(t, err)

	stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "2", chatGPTSyncDetail(2, true, "Question"), &details), BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Updated: 1}, stats)
	assert.Empty(t, replacedCopies(t, d, id), "appending makes no copy")
	session, err := d.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 4, session.MessageCount)
	after, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, after, 2)
	assert.Equal(t, before[0].ID, after[0].ID, "the retained assistant row stays in place")
	pins, err := d.ListPinnedMessages(t.Context(), id, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, before[0].ID, pins[0].MessageID)
}

func TestSyncChatGPTArchiveUpdatesAppendedTurns(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			d := testDB(t)
			d.SetArchiveContent(policy)
			details := 0
			detail := strings.ReplaceAll(chatGPTSyncDetail(1706745711, false, "Question"), `"metadata":{}`, `"metadata":{"model_slug":"gpt-4o"}`)
			stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745711", detail, &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			require.Equal(t, 1, stats.Imported)
			session, err := d.GetSessionFull(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			require.NotNil(t, session)
			require.Equal(t, 2, session.MessageCount)
			messages, err := d.GetAllMessages(t.Context(), session.ID)
			require.NoError(t, err)
			require.NotEmpty(t, messages)
			assert.Equal(t, "gpt-4o", messages[len(messages)-1].Model)

			detail = strings.Replace(chatGPTSyncDetail(1706745712, true, "Question"), `"parts":["Second answer"]},"status":"finished_successfully","metadata":{}`, `"parts":["Second answer"]},"status":"finished_successfully","metadata":{"model_slug":"gpt-5"}`, 1)
			stats, err = syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745712", detail, &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Updated)
			assert.Zero(t, stats.Errors)
			session, err = d.GetSessionFull(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, 4, session.MessageCount)
			assert.Equal(t, 2, session.UserMessageCount)
			assert.Empty(t, replacedCopies(t, d, session.ID), "appending makes no copy")
			require.NotNil(t, session.EndedAt)
			assert.Equal(t, "2024-02-01T00:01:52Z", *session.EndedAt)
			messages, err = d.GetAllMessages(t.Context(), session.ID)
			require.NoError(t, err)
			if policy.UsageOnly() {
				assert.Equal(t, []string{"", ""}, messageContents(messages), "usage-only archives retain assistant activity without transcript text")
			} else {
				assert.Equal(t, []string{"Question", "Answer", "Follow up", "Second answer"}, messageContents(messages))
			}
			var models []string
			for _, message := range messages {
				if message.Role == "assistant" {
					models = append(models, message.Model)
				}
			}
			assert.Equal(t, []string{"gpt-4o", "gpt-5"}, models)

			// Regenerating the later reply preserves the earlier reply's stored model.
			detail = strings.Replace(detail, `"parts":["Second answer"]`, `"parts":["Regenerated answer"]`, 1)
			detail = strings.Replace(detail, `"update_time":1.706745712e+09`, `"update_time":1706745712.5`, 1)
			stats, err = syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745712.5", detail, &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Updated)
			assert.Zero(t, stats.Errors)
			messages, err = d.GetAllMessages(t.Context(), session.ID)
			require.NoError(t, err)
			models = nil
			for _, message := range messages {
				if message.Role == "assistant" {
					models = append(models, message.Model)
				}
			}
			assert.Equal(t, []string{"gpt-4o", "gpt-5"}, models)
			if !policy.UsageOnly() {
				assert.Equal(t, []string{"Question", "Answer", "Follow up", "Regenerated answer"}, messageContents(messages))
			}

			// A metadata-only refresh with omitted models keeps both stored models.
			detail = strings.ReplaceAll(detail, `"metadata":{"model_slug":"gpt-5"}`, `"metadata":{}`)
			detail = strings.Replace(detail, `"update_time":1706745712.5`, `"update_time":1706745713`, 1)
			detail = strings.Replace(detail, `"title":"Tool"`, `"title":"Renamed"`, 1)
			_, err = syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745713", detail, &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			messages, err = d.GetAllMessages(t.Context(), session.ID)
			require.NoError(t, err)
			models = nil
			for _, message := range messages {
				if message.Role == "assistant" {
					models = append(models, message.Model)
				}
			}
			assert.Equal(t, []string{"gpt-4o", "gpt-5"}, models)

			stats, err = syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745713", detail, &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Skipped)
			assert.Equal(t, 4, details)
		})
	}
}

func TestSyncChatGPTUpdatesRetainedModelAndCachesFreshness(t *testing.T) {
	for _, initialModel := range []string{"", "gpt-4o-mini"} {
		t.Run(initialModel, func(t *testing.T) {
			d := testDB(t)
			details := 0
			detail := strings.ReplaceAll(chatGPTSyncDetail(1, false, "Question"), `"metadata":{}`, fmt.Sprintf(`"metadata":{"model_slug":%q}`, initialModel))
			_, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1", detail, &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			id := "chatgpt:" + chatGPTSyncID
			before, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, before, 2)
			require.Equal(t, initialModel, before[1].Model)
			preventChatGPTMessageIDReuse(t, d)
			_, err = d.PinMessage(t.Context(), id, before[1].ID, new("Keep this answer"))
			require.NoError(t, err)

			detail = strings.ReplaceAll(chatGPTSyncDetail(2, false, "Question"), `"metadata":{}`, `"metadata":{"model_slug":"gpt-4o"}`)
			fetch := chatGPTSyncFetch(t, "2", detail, &details)
			stats, err := syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Zero(t, stats.Errors)
			after, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, after, 2)
			wantModel := initialModel
			if wantModel == "" {
				wantModel = "gpt-4o"
			}
			assert.Equal(t, wantModel, after[1].Model)
			assert.Equal(t, before[1].ID, after[1].ID)
			assert.Equal(t, messageContents(before), messageContents(after))
			pins, err := d.ListPinnedMessages(t.Context(), id, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, before[1].ID, pins[0].MessageID)
			assert.Equal(t, new("Keep this answer"), pins[0].Note)

			stats, err = syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Zero(t, stats.Errors)
			assert.Equal(t, 1, stats.Skipped)
			assert.Equal(t, 2, details, "the third sync makes no detail request")
		})
	}
}

func TestSyncChatGPTUsageArchiveFillsModelWithUnchangedTimestamp(t *testing.T) {
	for _, model := range []string{"gpt-4o", ""} {
		t.Run("model="+model, func(t *testing.T) {
			d := testDB(t)
			d.SetArchiveContent(config.ArchiveContentUsage)
			detail := chatGPTSyncDetail(1706745710, false, "Question")
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations.json"), []byte("["+detail+"]"), 0o600))
			stats, err := ImportChatGPT(t.Context(), d, dir, t.TempDir(), nil)
			require.NoError(t, err)
			require.Equal(t, 1, stats.Imported)
			id := "chatgpt:" + chatGPTSyncID
			before, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, before, 1)
			require.Empty(t, before[0].Model)
			preventChatGPTMessageIDReuse(t, d)

			details := 0
			if model != "" {
				detail = strings.ReplaceAll(detail, `"metadata":{}`, `"metadata":{"model_slug":"gpt-4o"}`)
			}
			fetch := chatGPTSyncFetch(t, "1706745710", detail, &details)
			stats, err = syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Zero(t, stats.Errors)
			if model == "" {
				assert.Equal(t, ImportStats{Skipped: 1}, stats)
			} else {
				assert.Equal(t, ImportStats{Updated: 1}, stats)
			}
			after, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, after, 1)
			assert.Equal(t, model, after[0].Model)
			assert.Equal(t, before[0].ID, after[0].ID)
			assert.Empty(t, after[0].Content)

			stats, err = syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, ImportStats{Skipped: 1}, stats)
			assert.Equal(t, 1, details, "the next sync fetches no detail")
		})
	}
}

func TestSyncChatGPTRejectsInvalidSummary(t *testing.T) {
	for _, tc := range []struct {
		name string
		list string
	}{
		{name: "invalid UUID", list: `{"items":[{"id":"../../settings","update_time":1}],"total":1}`},
		{name: "missing update time", list: fmt.Sprintf(`{"items":[{"id":%q}],"total":1}`, chatGPTSyncID)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stats, err := syncChatGPT(t.Context(), testDB(t), func(_ context.Context, path string) (BrowserResponse, error) {
				if path == chatGPTRequest(chatGPTListRequest, "", 0, true) {
					return BrowserResponse{Status: 200, Body: []byte(`{"items":[],"total":0}`)}, nil
				}
				// The item must be rejected before any detail request; a detail fetch means the guard was removed.
				if path != chatGPTRequest(chatGPTListRequest, "", 0, false) {
					require.Failf(t, "unexpected ChatGPT detail request", "%s", path)
				}
				return BrowserResponse{Status: 200, Body: []byte(tc.list)}, nil
			}, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Errors)
		})
	}
}

// The size limit and 413 handling are shared by every platform.
func TestFetchBrowserOversizedResponse(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response BrowserResponse
	}{
		{name: "body over limit", response: BrowserResponse{Status: 200, Body: []byte(strings.Repeat("x", BrowserResponseLimit+1))}},
		{name: "413 status", response: BrowserResponse{Status: 413}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fetchBrowser(t.Context(), chatGPTPlatform(), func(context.Context, string) (BrowserResponse, error) {
				return tc.response, nil
			}, chatGPTRequest(chatGPTListRequest, "", 0, false))
			require.ErrorIs(t, err, ErrBrowserResponseTooLarge)
			require.EqualError(t, err, "ChatGPT response exceeds 32 MiB")
		})
	}
}

func chatGPTSyncFetch(t *testing.T, listUpdate string, detail string, details *int, conversationID ...string) func(context.Context, string) (BrowserResponse, error) {
	t.Helper()
	id := chatGPTSyncID
	if len(conversationID) > 0 {
		id = conversationID[0]
	}
	return func(_ context.Context, path string) (BrowserResponse, error) {
		switch path {
		case chatGPTRequest(chatGPTListRequest, "", 0, true):
			return BrowserResponse{Status: 200, Body: []byte(`{"items":[],"total":0}`)}, nil
		case chatGPTRequest(chatGPTListRequest, "", 0, false):
			return BrowserResponse{Status: 200, Body: []byte(fmt.Sprintf(`{"items":[{"id":%q,"update_time":%s}],"total":1,"limit":50,"offset":0}`, id, listUpdate))}, nil
		case chatGPTRequest(chatGPTDetailRequest, id, 0, false):
			*details++
			return BrowserResponse{Status: 200, Body: []byte(detail)}, nil
		default:
			require.Failf(t, "unexpected ChatGPT request path", "%s", path)
			return BrowserResponse{}, nil
		}
	}
}

func chatGPTSyncCapturedDetail(t *testing.T, id string, updated float64) string {
	t.Helper()
	var detail struct {
		Mapping     jsontext.Value `json:"mapping"`
		CurrentNode string         `json:"current_node"`
	}
	require.NoError(t, json.Unmarshal([]byte(chatGPTSyncDetail(updated, false, "Question")), &detail))
	return fmt.Sprintf(`{
		"title":null,
		"create_time":1787016340.016941,
		"update_time":%g,
		"moderation_results":[],
		"plugin_ids":[],
		"conversation_id":%q,
		"conversation_template_id":null,
		"gizmo_id":null,
		"gizmo_type":null,
		"is_archived":false,
		"is_starred":false,
		"safe_urls":[],
		"blocked_urls":[],
		"default_model_slug":null,
		"atlas_mode_enabled":false,
		"conversation_origin":null,
		"is_read_only":false,
		"voice":null,
		"async_status":null,
		"disabled_tool_ids":[],
		"is_temporary_chat":false,
		"is_do_not_remember":false,
		"memory_scope":null,
		"context_scopes":[],
		"sugar_item_id":null,
		"sugar_item_visible":false,
		"pinned_time":null,
		"is_study_mode":false,
		"owner":null,
		"sectioned_conversation":null,
		"mapping":%s,
		"current_node":%q,
		"context_truncation_continuation":null
	}`, updated, id, detail.Mapping, detail.CurrentNode)
}

func TestSyncChatGPTEquivalentTimestampsSkipSecondDetail(t *testing.T) {
	recent := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
	for _, tc := range []struct {
		name, listTime           string
		detailTime               float64
		wantDetails, wantSkipped int
		id, detail               string
	}{
		{"fractional", `"2025-01-02T03:04:05.678901+00:00"`, 1735787045.678901, 1, 1, chatGPTSyncID, ""},
		{"millisecond boundary", `"2025-01-02T03:04:05.679+00:00"`, 1735787045.679, 1, 1, chatGPTSyncID, ""},
		{"recent detail changed", strconv.Quote(recent.Format(time.RFC3339Nano)), float64(recent.Add(time.Minute).UnixMilli()) / 1000, 2, 1, chatGPTSyncID, ""},
		{
			name: "captured endpoint skew", listTime: `"2026-08-18T01:25:43.336713Z"`,
			detailTime: 1787016344.016941, wantDetails: 1, wantSkipped: 1,
			id:     "6a83b493-b890-83ea-915b-90410c25ef98",
			detail: chatGPTSyncCapturedDetail(t, "6a83b493-b890-83ea-915b-90410c25ef98", 1787016344.016941),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			details := 0
			detail := tc.detail
			if detail == "" {
				detail = chatGPTSyncDetail(tc.detailTime, false, "Question")
			}
			fetch := chatGPTSyncFetch(t, tc.listTime, detail, &details, tc.id)
			_, err := syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			stats, err := syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.wantSkipped, stats.Skipped)
			assert.Equal(t, tc.wantDetails, details)
		})
	}
}

// A chat with nothing to import yet is not fetched again until the list shows
// a change, and then imports normally.
func TestSyncChatGPTEmptyConversationFreshness(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
	}{
		{"empty mapping", `"mapping":{}`},
		{"selected null root", `"mapping":{"root":{"id":"root","message":null}},"current_node":"root"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			details := 0
			listTime := "1"
			const laterID = "00000003-0000-4000-8000-000000000000"
			fetch := func(_ context.Context, path string) (BrowserResponse, error) {
				switch path {
				case chatGPTRequest(chatGPTListRequest, "", 0, true):
					return BrowserResponse{Status: 200, Body: []byte(`{"items":[],"total":0}`)}, nil
				case chatGPTRequest(chatGPTListRequest, "", 0, false):
					return BrowserResponse{Status: 200, Body: []byte(`{"items":[{"id":"` + chatGPTSyncID + `","update_time":` + listTime + `},{"id":"` + laterID + `","update_time":1}],"total":2}`)}, nil
				case chatGPTRequest(chatGPTDetailRequest, chatGPTSyncID, 0, false):
					details++
					if listTime != "1" {
						return BrowserResponse{Status: 200, Body: []byte(chatGPTSyncDetail(2, false, "Question"))}, nil
					}
					return BrowserResponse{Status: 200, Body: []byte(`{"id":"` + chatGPTSyncID + `","update_time":1,` + tc.fields + `}`)}, nil
				case chatGPTRequest(chatGPTDetailRequest, laterID, 0, false):
					details++
					return BrowserResponse{Status: 200, Body: []byte(strings.ReplaceAll(chatGPTSyncDetail(1, false, "Question"), chatGPTSyncID, laterID))}, nil
				default:
					require.Failf(t, "unexpected ChatGPT request path", "%s", path)
					return BrowserResponse{}, nil
				}
			}
			stats, err := syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, ImportStats{Imported: 1, Skipped: 1}, stats)
			messages, err := d.GetAllMessages(t.Context(), "chatgpt:"+laterID)
			require.NoError(t, err)
			assert.Equal(t, []string{"Question", "Answer"}, messageContents(messages))
			session, err := d.GetSessionFull(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			assert.Nil(t, session, "empty chats stay out of the archive")

			stats, err = syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, ImportStats{Skipped: 2}, stats)
			assert.Equal(t, 2, details, "an unchanged empty chat is not fetched again")

			// The chat gains content, and the list shows a newer update time.
			listTime = "2"
			stats, err = syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, ImportStats{Imported: 1, Skipped: 1}, stats)
			assert.Equal(t, 3, details)
			session, err = d.GetSessionFull(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			require.NotNil(t, session, "a chat that gains content imports")
		})
	}
}

func TestSyncChatGPTRenameWithSameMessagesCountsUpdate(t *testing.T) {
	for _, rename := range []bool{true, false} {
		t.Run(fmt.Sprintf("rename=%t", rename), func(t *testing.T) {
			d := testDB(t)
			details := 0
			_, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745711", chatGPTSyncDetail(1706745711, false, "Question"), &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)

			id := "chatgpt:" + chatGPTSyncID
			require.NoError(t, d.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{
				HealthScore: new(42), QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion},
			}))
			require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(), id, []db.SecretFinding{{RuleName: "test-secret", Confidence: "high", LocationKind: "message", MessageOrdinal: 0, MatchStart: 0, MatchEnd: 5, RedactedMatch: "[redacted]"}}, 1, "test-rules"))
			findings, err := d.SessionSecretFindings(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, findings, 1)

			renamed := chatGPTSyncDetail(1706745712, false, "Question")
			wantTitle := "Tool"
			if rename {
				renamed = strings.Replace(renamed, `"title":"Tool"`, `"title":"Renamed"`, 1)
				wantTitle = "Renamed"
			}
			stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745712", renamed, &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, ImportStats{Updated: 1}, stats)
			stored, err := d.GetSessionFull(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.NotNil(t, stored.SessionName)
			assert.Equal(t, wantTitle, *stored.SessionName)
			require.NotNil(t, stored.EndedAt)
			assert.Equal(t, "2024-02-01T00:01:52Z", *stored.EndedAt)
			assert.Equal(t, new(42), stored.HealthScore)
			assert.Equal(t, db.CurrentQualitySignalVersion, stored.QualitySignalVersion)
			afterFindings, err := d.SessionSecretFindings(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, findings, afterFindings)
		})
	}
}

// chatGPTPopulatedList returns distinct conversation IDs.
func chatGPTPopulatedList(t *testing.T, count int) string {
	t.Helper()
	items := make([]string, 0, count)
	for i := range count {
		items = append(items, fmt.Sprintf(`{"id":"%08x-0000-4000-8000-000000000000","update_time":1}`, i+1))
	}
	return fmt.Sprintf(`{"items":[%s],"total":%d}`, strings.Join(items, ","), len(items))
}

func TestSyncChatGPTFormatErrorReportedAfterListEnds(t *testing.T) {
	for _, tc := range []struct {
		name, detail string
	}{
		{"missing mapping", `{"conversation_id":"%s"}`},
		{"null mapping", `{"conversation_id":"%s","mapping":null}`},
		{"array mapping", `{"conversation_id":"%s","mapping":[]}`},
		{"missing identity", `{"mapping":{},"update_time":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			details := 0
			fetch := func(_ context.Context, path string) (BrowserResponse, error) {
				if path == chatGPTRequest(chatGPTListRequest, "", 0, true) {
					return BrowserResponse{Status: 200, Body: []byte(`{"items":[],"total":0}`)}, nil
				}
				if path == chatGPTRequest(chatGPTListRequest, "", 0, false) {
					return BrowserResponse{Status: 200, Body: []byte(chatGPTPopulatedList(t, 50))}, nil
				}
				for i := 1; i <= 50; i++ {
					id := fmt.Sprintf("%08x-0000-4000-8000-000000000000", i)
					if path == chatGPTRequest(chatGPTDetailRequest, id, 0, false) {
						details++
						if i == 2 || i == 3 {
							detail := tc.detail
							if strings.Contains(detail, "%s") {
								detail = fmt.Sprintf(detail, id)
							}
							return BrowserResponse{Status: 200, Body: []byte(detail)}, nil
						}
						return BrowserResponse{Status: 200, Body: []byte(strings.ReplaceAll(chatGPTSyncDetail(1, false, "Question"), chatGPTSyncID, id))}, nil
					}
				}
				require.FailNow(t, "unexpected ChatGPT detail", path)
				return BrowserResponse{}, nil
			}
			for run := range 2 {
				stats, err := syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
				require.ErrorIs(t, err, ErrBrowserFormat)
				require.EqualError(t, err, "ChatGPT returned a conversation format this version can't read. Update AgentsView and try again")
				assert.Equal(t, 50+2*run, details, "unsupported details must be fetched again")
				if run == 0 {
					assert.Equal(t, 48, stats.Imported)
				} else {
					assert.Equal(t, 48, stats.Skipped)
				}
				assert.Equal(t, 2, stats.Errors)
				require.Len(t, stats.Refusals, 2)
			}
			messages, err := d.GetAllMessages(t.Context(), "chatgpt:00000001-0000-4000-8000-000000000000")
			require.NoError(t, err)
			assert.Equal(t, []string{"Question", "Answer"}, messageContents(messages))
		})
	}
}

func TestSyncChatGPTLongRetryAfterKeepsEarlierWrites(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		retryAfter   string
		wantRequests int
	}{
		{"429 long retry after", 429, "120", 1},
		{"429 overflowing retry after", 429, "99999999999999999999", 1},
		{"503 long retry after", 503, "120", 1},
		{"429 retries exhausted", 429, "0", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := testDB(t)
				rateLimitedRequests := 0
				stats, err := syncChatGPT(t.Context(), d, func(_ context.Context, path string) (BrowserResponse, error) {
					switch path {
					case chatGPTRequest(chatGPTListRequest, "", 0, true):
						return BrowserResponse{Status: 200, Body: []byte(`{"items":[],"total":0}`)}, nil
					case chatGPTRequest(chatGPTListRequest, "", 0, false):
						return BrowserResponse{Status: 200, Body: []byte(`{"items":[{"id":"` + chatGPTSyncID + `","update_time":1},{"id":"00000002-0000-4000-8000-000000000000","update_time":1}],"total":2}`)}, nil
					case chatGPTRequest(chatGPTDetailRequest, chatGPTSyncID, 0, false):
						return BrowserResponse{Status: 200, Body: []byte(chatGPTSyncDetail(1, false, "Question"))}, nil
					case chatGPTRequest(chatGPTDetailRequest, "00000002-0000-4000-8000-000000000000", 0, false):
						rateLimitedRequests++
						return BrowserResponse{Status: tc.status, RetryAfter: tc.retryAfter}, nil
					default:
						require.Failf(t, "unexpected ChatGPT request path", "%s", path)
						return BrowserResponse{}, nil
					}
				}, BrowserSyncOptions{}, nil)
				require.ErrorContains(t, err, "ChatGPT rate limited")
				assert.Equal(t, tc.wantRequests, rateLimitedRequests)
				assert.Equal(t, 1, stats.Imported)
				assert.Equal(t, 1, stats.Errors)
				messages, err := d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
				require.NoError(t, err)
				assert.Equal(t, []string{"Question", "Answer"}, messageContents(messages))
			})
		})
	}
}

func TestSyncChatGPTZipImageReconciliation(t *testing.T) {
	type imageCase struct {
		name, role, text         string
		regenerate, changedTime  bool
		changedParent, missingID bool
		extend, legacy           bool
	}
	for _, group := range []struct {
		name  string
		cases []imageCase
	}{
		{"ZIP image loss", []imageCase{
			{name: "regenerated assistant image", role: "assistant", text: "See this:", regenerate: true},
			{name: "different user branch with identical timestamp", role: "user", text: "See this:", regenerate: true},
			{name: "different user turn", role: "user", text: "See this:", changedTime: true},
			{name: "different parent", role: "user", text: "See this:", changedParent: true},
			{name: "missing identity", role: "user", text: "See this:", missingID: true},
			{name: "literal markdown and attachment", role: "user", text: "![image](https://example.com/image.png)"},
			{name: "control character", role: "user", text: `See\u0001 this:`},
		}},
		{"extension and legacy", []imageCase{
			{name: "extended text", role: "user", text: "See this:", extend: true},
			{name: "legacy identity", role: "user", text: "See this:", legacy: true},
			{name: "extended text and legacy identity", role: "user", text: "See this:", extend: true, legacy: true},
		}},
	} {
		t.Run(group.name, func(t *testing.T) {
			for _, tc := range group.cases {
				t.Run(tc.name, func(t *testing.T) {
					d := testDB(t)
					dir := t.TempDir()
					export := testjsonl.ChatGPTImageExport()
					body := strings.ReplaceAll(export["conversations-000.json"], "cg-1", chatGPTSyncID)
					body = strings.Replace(body, `"role":"user"`, `"role":"`+tc.role+`"`, 1)
					body = strings.Replace(body, "See this:", tc.text, 1)
					if tc.missingID {
						body = strings.Replace(body, `"id":"m1",`, "", 1)
					}
					if tc.extend {
						body = strings.Replace(body, `"asset_pointer":"file-service://file-img1"}]`, `"asset_pointer":"file-service://file-img1"}, " incomplete"]`, 1)
					}
					export["conversations-000.json"] = body
					for name, data := range export {
						require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600))
					}
					stats, err := ImportChatGPT(t.Context(), d, dir, t.TempDir(), nil)
					require.NoError(t, err)
					require.Equal(t, 1, stats.Imported)
					if tc.extend || tc.legacy {
						if tc.legacy {
							// ZIP imports on main predate source message identities.
							session, err := d.GetSessionFull(t.Context(), "chatgpt:"+chatGPTSyncID)
							require.NoError(t, err)
							require.NotNil(t, session)
							messages, err := d.GetAllMessages(t.Context(), session.ID)
							require.NoError(t, err)
							for i := range messages {
								messages[i].SourceUUID, messages[i].SourceParentUUID = "", ""
							}
							_, err = d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{Session: *session, Messages: messages, ReplaceMessages: true, SkipSignalUpdates: true}})
							require.NoError(t, err)
						}
						var conversations []map[string]any
						require.NoError(t, json.Unmarshal([]byte(export["conversations-000.json"]), &conversations))
						conversation := conversations[0]
						unchangedDetail, err := json.Marshal(conversation)
						require.NoError(t, err)
						// An unchanged sync fills source identities, so the combined
						// case skips it to extend legacy rows on its first sync.
						if !tc.extend || !tc.legacy {
							details := 0
							_, err = syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1", string(unchangedDetail), &details), BrowserSyncOptions{}, nil)
							require.NoError(t, err)
							assert.Empty(t, replacedCopies(t, d, "chatgpt:"+chatGPTSyncID))
						}
						if tc.extend {
							mapping := conversation["mapping"].(map[string]any)
							message := mapping["n1"].(map[string]any)["message"].(map[string]any)
							content := message["content"].(map[string]any)
							parts := content["parts"].([]any)
							parts[len(parts)-1] = " incomplete text"
						}
						id := conversation["id"].(string)
						before, err := d.GetAllMessages(t.Context(), "chatgpt:"+id)
						require.NoError(t, err)
						require.NotEmpty(t, before)
						preventChatGPTMessageIDReuse(t, d)
						assert.Contains(t, strings.Join(messageContents(before), "\n"), "![image](")
						// Append a user turn to the same export graph; browser parsing has no assets.
						mapping := conversation["mapping"].(map[string]any)
						mapping["follow-up"] = map[string]any{
							"id": "follow-up", "parent": conversation["current_node"],
							"message": map[string]any{
								"id": "follow-up", "author": map[string]any{"role": "user"},
								"content": map[string]any{"content_type": "text", "parts": []string{"Follow up"}},
							},
						}
						conversation["current_node"], conversation["update_time"] = "follow-up", 2
						detail, err := json.Marshal(conversation)
						require.NoError(t, err)
						fetch := func(_ context.Context, path string) (BrowserResponse, error) {
							switch path {
							case chatGPTRequest(chatGPTListRequest, "", 0, true):
								return BrowserResponse{Status: 200, Body: []byte(`{"items":[],"total":0}`)}, nil
							case chatGPTRequest(chatGPTListRequest, "", 0, false):
								return BrowserResponse{Status: 200, Body: []byte(fmt.Sprintf(`{"items":[{"id":%q,"update_time":2}],"total":1}`, id))}, nil
							case chatGPTRequest(chatGPTDetailRequest, id, 0, false):
								return BrowserResponse{Status: 200, Body: detail}, nil
							default:
								require.Failf(t, "unexpected ChatGPT request path", "%s", path)
								return BrowserResponse{}, nil
							}
						}
						stats, err = syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
						require.NoError(t, err)
						assert.Equal(t, 1, stats.Updated)
						assert.Zero(t, stats.Errors)
						after, err := d.GetAllMessages(t.Context(), "chatgpt:"+id)
						require.NoError(t, err)
						require.Len(t, after, len(before)+1)
						for i := range before {
							want := before[i].Content
							if tc.extend && i == 0 {
								want += " text"
							}
							assert.Equal(t, want, after[i].Content)
							assert.Equal(t, before[i].ID, after[i].ID)
						}
						assert.Contains(t, after[0].Content, "![image](")
						if tc.extend {
							assert.Contains(t, after[0].Content, " incomplete text")
						}
						assert.Equal(t, "Follow up", after[len(before)].Content)
						stored, err := d.GetSessionFull(t.Context(), "chatgpt:"+id)
						require.NoError(t, err)
						require.NotNil(t, stored)
						require.NotNil(t, stored.FirstMessage)
						assert.Equal(t, after[0].Content, *stored.FirstMessage)
						require.NoError(t, d.UpsertProviderStatHash(t.Context(), parser.AgentChatGPT, "chatgpt:"+id, 0))
						detail = []byte(strings.Replace(string(detail), "See this:", "Changed text:", 1))
						stats, err = syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
						require.NoError(t, err)
						assert.Equal(t, 1, stats.Updated)
						assert.Empty(t, stats.Refusals)
						unchanged, err := d.GetAllMessages(t.Context(), "chatgpt:"+id)
						require.NoError(t, err)
						assert.Contains(t, unchanged[0].Content, "Changed text:")
					} else {
						before, err := d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
						require.NoError(t, err)
						require.Len(t, before, 1)
						require.Contains(t, before[0].Content, "asset://")
						preventChatGPTMessageIDReuse(t, d)
						if tc.regenerate {
							body = strings.Replace(body, `"id":"m1"`, `"id":"m2"`, 1)
						}
						if tc.regenerate || tc.changedTime {
							body = strings.Replace(body, "file-service://file-img1", "file-service://file-img2", 1)
							body = strings.Replace(body, `"update_time":1706745660.0`, `"update_time":1706745720.0`, 1)
						}
						if tc.changedTime {
							body = strings.Replace(body, `"id":"m1","create_time":1706745600.0,`, `"id":"m1","create_time":1706745720.0,`, 1)
						}
						if tc.changedParent {
							body = strings.Replace(body, `"parent":"r"`, `"parent":null`, 1)
						}
						detail := strings.TrimSuffix(strings.TrimPrefix(body, "["), "]")
						details := 0
						_, err = syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745720", detail, &details), BrowserSyncOptions{}, nil)
						require.NoError(t, err)
						after, err := d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
						require.NoError(t, err)
						require.Len(t, after, 1)
						if tc.regenerate || tc.changedTime || tc.changedParent {
							assert.Equal(t, "See this:\n[image unavailable]", after[0].Content)
							copies := replacedCopies(t, d, "chatgpt:"+chatGPTSyncID)
							require.Len(t, copies, 1)
							saved, err := d.GetAllMessages(t.Context(), copies[0].ID)
							require.NoError(t, err)
							assert.Equal(t, messageContents(before), messageContents(saved))
							// Force another fetch to check that the same loss creates only one copy.
							require.NoError(t, d.UpsertProviderStatHash(t.Context(), parser.AgentChatGPT, "chatgpt:"+chatGPTSyncID, 0))
							_, err = syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745720", detail, &details), BrowserSyncOptions{}, nil)
							require.NoError(t, err)
							assert.Len(t, replacedCopies(t, d, "chatgpt:"+chatGPTSyncID), 1)
						} else {
							assert.Equal(t, before[0].Content, after[0].Content)
							assert.Equal(t, before[0].ContentLength, after[0].ContentLength)
							assert.Equal(t, before[0].ID, after[0].ID)
							assert.Empty(t, replacedCopies(t, d, "chatgpt:"+chatGPTSyncID))
						}
					}
				})
			}
		})
	}
}

func TestSyncChatGPTUpdatesArchivedToolCalls(t *testing.T) {
	for _, tc := range []struct {
		name, initial, later string
	}{
		{"additional call", chatGPTChainConv(chatGPTNodeSpec{"user", "text", "Run print(42)"}, chatGPTNodeSpec{"assistant", "text", "Running it."}), chatGPTToolRunConv("42", false)},
		{"changed result", chatGPTToolRunConv("41", false), chatGPTToolRunConv("42", false)},
		{"filled result", chatGPTToolRunConv("", false), chatGPTToolRunConv("42", false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			details := 0
			var before []db.Message
			for i, body := range []string{tc.initial, tc.later} {
				body = strings.ReplaceAll(body, "cg-tool", chatGPTSyncID)
				body = strings.Replace(body, `"update_time":1706745710.0`, fmt.Sprintf(`"update_time":%d`, i+1), 1)
				body = strings.TrimSuffix(strings.TrimPrefix(body, "["), "]")
				_, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, strconv.Itoa(i+1), body, &details), BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				if i == 0 {
					messages, err := d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
					require.NoError(t, err)
					require.Len(t, messages, 2)
					before = messages
					preventChatGPTMessageIDReuse(t, d)
					_, err = d.PinMessage(t.Context(), "chatgpt:"+chatGPTSyncID, messages[1].ID, nil)
					require.NoError(t, err)
				}
			}
			messages, err := d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			require.Len(t, messages, 2)
			require.Len(t, messages[1].ToolCalls, 1)
			assert.Equal(t, "code_interpreter", messages[1].ToolCalls[0].ToolName)
			assert.Contains(t, messages[1].ToolCalls[0].ResultContent, "42")
			if tc.name == "filled result" {
				assert.Equal(t, before[0].ID, messages[0].ID)
				assert.Equal(t, before[1].ID, messages[1].ID)
			}
			pins, err := d.ListPinnedMessages(t.Context(), "chatgpt:"+chatGPTSyncID, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, 1, pins[0].Ordinal)
		})
	}
}

func TestSyncChatGPTModelAfterToolPayloadExpiry(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.ToolPayloadRetentionDays = 30
	ctx := t.Context()
	body := chatGPTChainConvID(chatGPTSyncID, chatGPTNodeSpec{"user", "text", "Plan lunch"},
		chatGPTNodeSpec{"assistant", "code", "lunch"})
	body = strings.Replace(body, `"content":{"content_type":"code"`, `"recipient":"web","content":{"content_type":"code"`, 1)
	for i := range 3 {
		result, err := webchat.ParseChatGPTConversation([]byte(strings.Trim(body, "[]")))
		require.NoError(t, err)
		require.Len(t, result.Messages, 2)
		if i > 0 {
			d.ToolPayloadRetentionDays = 0
			result.Messages[1].Model = "model-a"
		}
		_, err = syncChatGPTConversation(ctx, d, result)
		require.NoError(t, err)
		rows, err := d.GetAllMessages(ctx, result.Session.ID)
		require.NoError(t, err)
		require.Len(t, rows, 2)
		require.Len(t, rows[1].ToolCalls, 1)
		assert.Empty(t, rows[1].ToolCalls[0].InputJSON)
		assert.Empty(t, replacedCopies(t, d, result.Session.ID))
		if i > 0 {
			assert.Equal(t, "model-a", rows[1].Model)
		}
	}
}

func TestSyncChatGPTAppendAfterToolPayloadExpiry(t *testing.T) {
	t.Parallel()
	for _, days := range []int{30, 0} {
		t.Run(fmt.Sprintf("retention=%d", days), func(t *testing.T) {
			t.Parallel()
			d := testDB(t)
			d.ToolPayloadRetentionDays = 30
			ctx := t.Context()
			first := strings.ReplaceAll(chatGPTToolRunConv("41", false), "print(42)", "print(41)")
			initial, err := webchat.ParseChatGPTConversation([]byte(strings.Trim(first, "[]")))
			require.NoError(t, err)
			_, err = syncChatGPTConversation(ctx, d, initial)
			require.NoError(t, err)
			id := initial.Session.ID
			before, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, before, 2)
			require.Len(t, before[1].ToolCalls, 1)
			require.Empty(t, before[1].ToolCalls[0].ResultContent)
			require.Positive(t, before[1].ToolCalls[0].ResultContentLength)

			d.ToolPayloadRetentionDays = days
			body := chatGPTTwoToolRunsConv("41", "42")
			next, err := webchat.ParseChatGPTConversation([]byte(strings.Trim(body, "[]")))
			require.NoError(t, err)
			require.Len(t, next.Messages, 4)
			next.Messages[3].Timestamp = time.Now().UTC()
			status, err := syncChatGPTConversation(ctx, d, next)
			require.NoError(t, err)
			assert.Equal(t, importUpdated, status)
			assert.Empty(t, replacedCopies(t, d, id))
			after, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, after, 4)
			assert.Equal(t, before[1].ID, after[1].ID)
			require.Len(t, after[1].ToolCalls, 1)
			assert.Empty(t, after[1].ToolCalls[0].ResultContent)
			require.Len(t, after[3].ToolCalls, 1)
			assert.Contains(t, after[3].ToolCalls[0].ResultContent, "42")

			// A same-length edit to the recent result still replaces history.
			edited, err := webchat.ParseChatGPTConversation([]byte(strings.Trim(chatGPTTwoToolRunsConv("41", "43"), "[]")))
			require.NoError(t, err)
			edited.Messages[3].Timestamp = next.Messages[3].Timestamp
			_, err = syncChatGPTConversation(ctx, d, edited)
			require.NoError(t, err)
			assert.Len(t, replacedCopies(t, d, id), 1)
		})
	}
}

func TestSyncChatGPTBlockedResultsStayUnchanged(t *testing.T) {
	d := testDB(t)
	d.SetBlockedResultFilter(ingest.BlockedResultFilter([]string{"bash"}), ingest.ComputeSignalsAndSecrets)
	body := strings.ReplaceAll(chatGPTToolRunConv("private output", false), "cg-tool", chatGPTSyncID)
	body = strings.TrimSuffix(strings.TrimPrefix(body, "["), "]")
	details := 0
	for i := range 2 {
		if i == 1 {
			require.NoError(t, d.UpsertProviderStatHash(t.Context(), parser.AgentChatGPT, "chatgpt:"+chatGPTSyncID, 0))
		}
		stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745710", body, &details), BrowserSyncOptions{}, nil)
		require.NoError(t, err)
		assert.Zero(t, stats.Errors)
		if i == 1 {
			assert.Zero(t, stats.Updated)
		}
		messages, err := d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
		require.NoError(t, err)
		require.Len(t, messages, 2)
		require.Len(t, messages[1].ToolCalls, 1)
		assert.Empty(t, messages[1].ToolCalls[0].ResultContent)
	}
	assert.Equal(t, 2, details)
}

func TestSyncChatGPTUpdatesToolResultLengthsUnderTranscriptsPolicy(t *testing.T) {
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentTranscripts)
	details := 0
	for i, tc := range []struct {
		output string
		length int
	}{{"41", 10}, {"42000", 13}} {
		body := strings.ReplaceAll(chatGPTToolRunConv(tc.output, false), "cg-tool", chatGPTSyncID)
		body = strings.Replace(body, `"update_time":1706745710.0`, fmt.Sprintf(`"update_time":%d`, i+1), 1)
		body = strings.TrimSuffix(strings.TrimPrefix(body, "["), "]")
		stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, strconv.Itoa(i+1), body, &details), BrowserSyncOptions{}, nil)
		require.NoError(t, err)
		assert.Zero(t, stats.Errors)
		if i == 1 {
			assert.Equal(t, 1, stats.Updated)
		}
		messages, err := d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
		require.NoError(t, err)
		require.Len(t, messages, 2)
		require.Len(t, messages[1].ToolCalls, 1)
		assert.Empty(t, messages[1].ToolCalls[0].ResultContent)
		assert.Equal(t, tc.length, messages[1].ToolCalls[0].ResultContentLength)
		if i == 0 {
			_, err = d.PinMessage(t.Context(), "chatgpt:"+chatGPTSyncID, messages[1].ID, new("Keep this result"))
			require.NoError(t, err)
		}
	}
	pins, err := d.ListPinnedMessages(t.Context(), "chatgpt:"+chatGPTSyncID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 1, pins[0].Ordinal)
	assert.Equal(t, new("Keep this result"), pins[0].Note)
}

func TestSyncChatGPTPagesActiveAndArchivedLists(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withTotal    bool
		wantImported int
		wantPaths    []string
	}{
		{
			name: "with total", withTotal: true, wantImported: 52,
			wantPaths: []string{
				"/backend-api/conversations?offset=0&limit=50&order=updated&is_archived=false",
				"/backend-api/conversations?offset=50&limit=50&order=updated&is_archived=false",
				"/backend-api/conversations?offset=0&limit=50&order=updated&is_archived=true",
				"/backend-api/conversations?offset=50&limit=50&order=updated&is_archived=true",
			},
		},
		{
			name: "short pages without total", wantImported: 1,
			wantPaths: []string{
				"/backend-api/conversations?offset=0&limit=50&order=updated&is_archived=false",
				"/backend-api/conversation/" + chatGPTSyncID,
				"/backend-api/conversations?offset=1&limit=50&order=updated&is_archived=false",
				"/backend-api/conversations?offset=0&limit=50&order=updated&is_archived=true",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			var paths []string
			details := 0
			fetch := func(_ context.Context, path string) (BrowserResponse, error) {
				isDetail := strings.HasPrefix(path, "/backend-api/conversation/")
				if !tc.withTotal || !isDetail {
					paths = append(paths, path)
				}
				if isDetail {
					id := strings.TrimPrefix(path, "/backend-api/conversation/")
					_, err := uuid.Parse(id)
					require.NoError(t, err, "unexpected request %s", path)
					details++
					return BrowserResponse{Status: 200, Body: []byte(strings.ReplaceAll(chatGPTSyncDetail(1, false, "Question"), chatGPTSyncID, id))}, nil
				}
				body := ""
				switch path {
				case "/backend-api/conversations?offset=0&limit=50&order=updated&is_archived=false":
					body = `{"items":[{"id":"` + chatGPTSyncID + `","update_time":1}]}`
					if tc.withTotal {
						body = strings.Replace(chatGPTPopulatedList(t, 50), `"total":50`, `"total":51`, 1)
					}
				case "/backend-api/conversations?offset=0&limit=50&order=updated&is_archived=true":
					body = `{"items":[]}`
					if tc.withTotal {
						// Shared summaries exercise deduplication when a chat moves between lists.
						body = strings.Replace(chatGPTPopulatedList(t, 50), `"total":50`, `"total":51`, 1)
					}
				case "/backend-api/conversations?offset=1&limit=50&order=updated&is_archived=false":
					require.False(t, tc.withTotal, "unexpected request %s", path)
					body = `{"items":[]}`
				case "/backend-api/conversations?offset=50&limit=50&order=updated&is_archived=false":
					require.True(t, tc.withTotal, "unexpected request %s", path)
					body = `{"items":[{"id":"11111111-1111-4111-8111-111111111111","update_time":1}],"total":51}`
				case "/backend-api/conversations?offset=50&limit=50&order=updated&is_archived=true":
					require.True(t, tc.withTotal, "unexpected request %s", path)
					body = `{"items":[{"id":"22222222-2222-4222-8222-222222222222","update_time":1}],"total":51}`
				default:
					require.Failf(t, "unexpected request", "%s", path)
				}
				return BrowserResponse{Status: 200, Body: []byte(body)}, nil
			}
			stats, err := syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.wantImported, stats.Imported)
			assert.Zero(t, stats.Errors)
			assert.Equal(t, tc.wantImported, details)
			assert.Equal(t, tc.wantPaths, paths)
			if tc.withTotal {
				stats, err = syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				assert.Equal(t, 52, stats.Skipped)
				assert.Equal(t, 52, details)
				assert.Len(t, paths, 8, "both lists are paged on every sync")
			}
		})
	}
}

func TestSyncChatGPTBackfillsLegacyIdentityBeforeReplacingEditedTurn(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts} {
		t.Run(string(policy), func(t *testing.T) {
			d := testDB(t)
			d.SetArchiveContent(policy)
			details := 0
			detail := strings.Trim(chatGPTChainConvID(chatGPTSyncID,
				chatGPTNodeSpec{"user", "text", "Question"},
				chatGPTNodeSpec{"assistant", "text", "Answer"},
				chatGPTNodeSpec{"user", "text", "Follow up"},
			), "[]")
			result, err := webchat.ParseChatGPTConversation([]byte(detail))
			require.NoError(t, err)
			legacy := identityMessages(result.Session.ID, result.Messages)
			for i := range legacy {
				legacy[i].SourceUUID, legacy[i].SourceParentUUID = "", ""
			}
			_, err = d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
				Session: importedSession(result.Session), Messages: legacy,
				ReplaceMessages: true, SkipSignalUpdates: true,
			}})
			require.NoError(t, err)
			id := "chatgpt:" + chatGPTSyncID
			seeded, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, seeded, 3)
			preventChatGPTMessageIDReuse(t, d)
			_, err = d.PinMessage(t.Context(), id, seeded[2].ID, new("Keep the original"))
			require.NoError(t, err)
			stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745710", detail, &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Updated)
			before, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, before, 3)
			assert.Equal(t, "m-n3", before[2].SourceUUID)
			assert.Equal(t, "n2", before[2].SourceParentUUID)
			assert.Equal(t, seeded[2].ID, before[2].ID)

			detail = strings.NewReplacer(`"id":"m-n3"`, `"id":"new-user-message"`,
				`"Follow up"`, `"Follow up with more detail"`,
				`"update_time":1706745710.0`, `"update_time":1706745711`).Replace(detail)
			stats, err = syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745711", detail, &details), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Zero(t, stats.Errors)
			assert.Equal(t, 1, stats.Updated)
			after, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, after, 3)
			assert.Equal(t, "Follow up with more detail", after[2].Content)
			assert.Equal(t, "new-user-message", after[2].SourceUUID)
			pins, err := d.ListPinnedMessages(t.Context(), id, "")
			require.NoError(t, err)
			assert.Empty(t, pins, "the changed source turn no longer owns the original pin")
			copies := replacedCopies(t, d, id)
			require.Len(t, copies, 1)
			assert.True(t, d.IsSessionTrashed(t.Context(), copies[0].ID))
			original, err := d.GetAllMessages(t.Context(), copies[0].ID)
			require.NoError(t, err)
			require.Len(t, original, 3)
			assert.Equal(t, "Follow up", original[2].Content)
			assert.Equal(t, "m-n3", original[2].SourceUUID)
			pins, err = d.ListPinnedMessages(t.Context(), copies[0].ID, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, original[2].ID, pins[0].MessageID)
			assert.Equal(t, new("Keep the original"), pins[0].Note)
		})
	}
}

func TestSyncChatGPTReplacesShorterBranchAndPreservesLostPins(t *testing.T) {
	d := testDB(t)
	details := 0
	_, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1", chatGPTSyncDetail(1, true, "Question"), &details), BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	id := "chatgpt:" + chatGPTSyncID
	before, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, before, 4)
	_, err = d.PinMessage(t.Context(), id, before[3].ID, nil)
	require.NoError(t, err)
	stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "2", chatGPTSyncDetail(2, false, "Edited question"), &details), BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Updated)
	after, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, []string{"Edited question", "Answer"}, messageContents(after))
	copies := replacedCopies(t, d, id)
	require.Len(t, copies, 1)
	saved, err := d.GetAllMessages(t.Context(), copies[0].ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"Question", "Answer", "Follow up", "Second answer"}, messageContents(saved))
	pins, err := d.ListPinnedMessages(t.Context(), copies[0].ID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 3, pins[0].Ordinal)
	require.NoError(t, d.UpsertProviderStatHash(t.Context(), parser.AgentChatGPT, id, 0))
	_, err = syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "2", chatGPTSyncDetail(2, false, "Edited question"), &details), BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Len(t, replacedCopies(t, d, id), 1, "re-syncing the same shorter branch makes no further copy")
}

// Under usage-only storage a chat can keep its stored assistant rows as a
// prefix while losing messages that storage dropped. That is not an append:
// Sync replaces the chat and keeps the previous version in the Trash.
func TestSyncChatGPTUsageArchiveShorterCompatiblePrefixKeepsTrashedCopy(t *testing.T) {
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentUsage)
	details := 0
	longer := strings.Trim(chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Question"},
		chatGPTNodeSpec{"assistant", "text", "Answer"},
		chatGPTNodeSpec{"user", "text", "Follow up"},
		chatGPTNodeSpec{"user", "text", "Another"},
		chatGPTNodeSpec{"user", "text", "And another"},
	), "[]")
	stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1", longer, &details), BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	require.Equal(t, ImportStats{Imported: 1}, stats)
	id := "chatgpt:" + chatGPTSyncID
	before, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, before, 1, "usage-only storage keeps only the assistant row")

	shorter := strings.Trim(chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Question"},
		chatGPTNodeSpec{"assistant", "text", "Answer"},
		chatGPTNodeSpec{"user", "text", "Follow up"},
		chatGPTNodeSpec{"assistant", "text", "Second answer"},
	), "[]")
	stats, err = syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "2", strings.Replace(shorter, `"update_time":1706745710.0`, `"update_time":2`, 1), &details), BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Updated: 1}, stats)
	session, err := d.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 4, session.MessageCount)
	copies := replacedCopies(t, d, id)
	require.Len(t, copies, 1)
	assert.True(t, d.IsSessionTrashed(t.Context(), copies[0].ID))
	assert.Equal(t, 5, copies[0].MessageCount)
}

func TestSyncChatGPTDetailVersionAge(t *testing.T) {
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	old := now.Add(-chatGPTQuietAge)
	recent := now.Add(-time.Minute)
	for _, tc := range []struct {
		name   string
		listed time.Time
		detail time.Time
		want   bool
	}{
		{"recent within skew", recent, recent.Add(-5 * time.Second), true},
		{"recent detail ahead", recent, recent.Add(6 * time.Second), false},
		{"quiet detail ahead", old.Add(-time.Minute), old, true},
		{"quiet detail still too recent", old.Add(-time.Minute), old.Add(time.Second), false},
		{"quiet detail behind list", old, old.Add(-time.Minute), false},
		{"missing detail time", old, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, canCacheChatGPTDetail(tc.listed, tc.detail, now))
		})
	}
}

func TestSyncChatGPTCachesQuietDetailAheadOfList(t *testing.T) {
	d := testDB(t)
	quiet := time.Now().Add(-48 * time.Hour).Unix()
	details := 0
	id := "chatgpt:" + chatGPTSyncID

	run := func(listTime, detailTime int64, followup bool) ImportStats {
		t.Helper()
		body := chatGPTSyncDetail(float64(detailTime), followup, "Question")
		stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, strconv.FormatInt(listTime, 10), body, &details), BrowserSyncOptions{}, nil)
		require.NoError(t, err)
		require.Zero(t, stats.Errors)
		return stats
	}

	assert.Equal(t, 1, run(quiet, quiet+90, false).Imported)
	_, fresh, err := d.GetProviderStatHash(t.Context(), parser.AgentChatGPT, id)
	require.NoError(t, err)
	require.True(t, fresh, "a successful quiet import records the list's observed version")
	assert.Equal(t, 1, run(quiet, quiet+90, false).Skipped)
	assert.Equal(t, 1, details, "an unchanged list version must not fetch the quiet detail again")

	assert.Equal(t, 1, run(quiet+180, quiet+240, true).Updated)
	assert.Equal(t, 2, details, "a changed list version must fetch the detail")
	assert.Equal(t, 1, run(quiet+180, quiet+240, true).Skipped)
	assert.Equal(t, 2, details)
}

func TestSyncChatGPTRetriesRecentDetailAheadOfList(t *testing.T) {
	d := testDB(t)
	recent := time.Now().Add(-2 * time.Minute).Unix()
	details := 0
	for range 2 {
		body := chatGPTSyncDetail(float64(recent+90), false, "Question")
		fetch := chatGPTSyncFetch(t, strconv.FormatInt(recent, 10), body, &details)
		stats, err := syncChatGPT(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
		require.NoError(t, err)
		require.Zero(t, stats.Errors)
	}
	assert.Equal(t, 2, details)
	_, fresh, err := d.GetProviderStatHash(t.Context(), parser.AgentChatGPT, "chatgpt:"+chatGPTSyncID)
	require.NoError(t, err)
	assert.False(t, fresh)
}

func TestChatGPTRepairsArchivedPrograms(t *testing.T) {
	for _, role := range []string{"assistant", "tool"} {
		for _, source := range []string{"export", "browser"} {
			t.Run(role+"/"+source, func(t *testing.T) {
				d := testDB(t)
				ctx := t.Context()
				dir := t.TempDir()
				body := strings.ReplaceAll(chatGPTToolRunConv("42", false), "cg-tool", chatGPTSyncID)
				if role == "assistant" {
					body = strings.Replace(body, `"author":{"role":"tool"},"content":{"content_type":"code"`, `"author":{"role":"assistant"},"recipient":"python","content":{"content_type":"code"`, 1)
				}
				id := "chatgpt:" + chatGPTSyncID
				details := 0
				load := func() {
					t.Helper()
					if source == "browser" {
						_, err := syncChatGPT(ctx, d, chatGPTSyncFetch(t, "1706745710", strings.Trim(body, "[]"), &details), BrowserSyncOptions{}, nil)
						require.NoError(t, err)
					} else {
						require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations.json"), []byte(body), 0o600))
						stats, err := ImportChatGPT(ctx, d, dir, t.TempDir(), nil)
						require.NoError(t, err)
						require.Zero(t, stats.Errors)
					}
				}
				read := func() db.Message {
					t.Helper()
					rows, err := d.GetAllMessages(ctx, id)
					require.NoError(t, err)
					require.NotEmpty(t, rows)
					row := rows[len(rows)-1]
					require.Len(t, row.ToolCalls, 1)
					assert.JSONEq(t, `{"command":"print(42)"}`, row.ToolCalls[0].InputJSON)
					assert.Contains(t, row.ToolCalls[0].ResultContent, "42")
					return row
				}
				load()
				before := read()
				// Recreate the earlier parser's rows and browser freshness marker.
				require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
					query := "UPDATE tool_calls SET input_json = NULL WHERE session_id = ?"
					if role == "assistant" {
						query = "DELETE FROM tool_calls WHERE session_id = ?"
					}
					if _, err := tx.ExecContext(ctx, query, id); err != nil || role != "assistant" {
						return err
					}
					program := "```\nprint(42)\n```"
					_, err := tx.ExecContext(ctx, "UPDATE messages SET content = ?, content_length = ? WHERE id = ?",
						program, len(program), before.ID)
					return err
				}))
				if source == "browser" {
					session, err := d.GetSessionFull(ctx, id)
					require.NoError(t, err)
					require.NoError(t, d.UpsertProviderStatHash(ctx, parser.AgentChatGPT, id, browserFreshness("1706745709000", session)))
				}
				load()
				assert.Equal(t, before.ID, read().ID)
				for source, pattern := range map[string]string{"tool_input": "print(42)", "tool_result": "42"} {
					hits, err := d.SearchContent(ctx, db.ContentSearchFilter{Pattern: pattern, Mode: "substring", Sources: []string{source}, Limit: 10, IncludeOneShot: true})
					require.NoError(t, err)
					assert.Len(t, hits.Matches, 1)
				}
			})
		}
	}
}

func TestSyncChatGPTListsFailedChatUnderItsRename(t *testing.T) {
	const id = "chatgpt:" + chatGPTSyncID
	d := testDB(t)
	details := 0
	_, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745710", chatGPTSyncDetail(1706745710, false, "Question"), &details), BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	require.NoError(t, d.RenameSession(t.Context(), id, new("My rename")))

	stats, err := syncChatGPT(t.Context(), d, chatGPTSyncFetch(t, "1706745720", "{", &details), BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assertImportRefusal(t, stats, id, RefusalTransient)
	assert.Equal(t, "My rename", stats.Refusals[0].Title)
}
