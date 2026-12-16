package parser

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func fxV2Log(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v2", "session-a", "log.jsonl")
	fxV2WriteLog(t, path, lines)
	return path
}

func fxV2WriteLog(t *testing.T, path string, lines []string) {
	t.Helper()
	lines = append([]string{`{"v":1,"kind":"session_created","id":"session-a","workspace":"/example/project"}`}, lines...)
	for i, line := range lines {
		var frame map[string]jsontext.Value
		require.NoError(t, json.Unmarshal([]byte(line), &frame))
		frame["seq"] = jsontext.Value(strconv.Itoa(i + 1))
		frame["ts"] = jsontext.Value(strconv.FormatInt(1735689601000+int64(i)*1000, 10))
		encoded, err := json.Marshal(frame)
		require.NoError(t, err)
		lines[i] = string(encoded)
	}
	writeSourceFile(t, path, strings.Join(lines, "\n")+"\n")
}

func fxV2Item(kind, data string) string {
	return fmt.Sprintf(`{"v":1,"kind":"item","turn":1,"type":%q,"data":%s}`, kind, data)
}

func TestFxV2Discovery(t *testing.T) {
	path := fxV2Log(t, fxV2Item("user", `{"text":"Hello"}`))
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	writeSourceFile(t, filepath.Join(root, "session-a", "events.jsonl"), `{}`)
	writeSourceFile(t, filepath.Join(root, "v2", "index.jsonl"), `{}`)
	writeSourceFile(t, filepath.Join(root, "v2", ".hidden", "log.jsonl"), `{}`)
	provider, ok := NewProvider(AgentFx, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, path, sources[0].DisplayPath)
	writeSourceFile(t, filepath.Join(root, "unrelated", "events.jsonl"), `{}`)
	p := provider.(*fxSessionProvider)
	lookupSources := p.sources.(JSONLSourceSet)
	descend := lookupSources.options.DescendPath
	lookupSources.options.DescendPath = func(root, path string) bool {
		assert.NotEqual(t, "unrelated", filepath.Base(path), "ID lookup must not enumerate unrelated sessions")
		return descend(root, path)
	}
	p.sources = lookupSources

	source, found, err := provider.FindSource(t.Context(), FindSourceRequest{FullSessionID: "fx:session-a", StoredFilePath: filepath.Join(root, "session-a", "events.jsonl"), RequireFreshSource: true})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, path, source.DisplayPath)
}

func TestFxV2SupersededTurn(t *testing.T) {
	call := fxV2Item("tool_call", `{"call_id":"read","tool_name":"read_file","arguments_json":"{}","argument_integrity":"valid","final_identity":"valid"}`)
	result := fxV2Item("tool_result", `{"call_id":"read","tool_name":"read_file","status":"success","preview":"abc","stored_bytes":3,"output_bytes":3,"provider_native":false,"completeness":"complete"}`)
	for _, repeated := range []bool{false, true} {
		t.Run(strconv.FormatBool(repeated), func(t *testing.T) {
			lines := []string{fxV2Item("assistant", `{"text":"Kept"}`), `{"v":1,"kind":"turn_started","turn":1}`, call, result, fxV2Item("superseded", `{}`), fxV2Item("assistant", `{"text":"Stale"}`), `{"v":1,"kind":"turn_started","turn":2}`, call, result}
			wantCount := 2
			wantSource := FXCompleteFileResultSourcePrefix + "read_file"
			if repeated {
				lines = append(lines, result)
				wantCount = 3
				wantSource = "tool_result"
			}
			_, messages, err := parseFxV2Session(t.Context(), fxV2Log(t, lines...), "local")
			require.NoError(t, err)
			require.Len(t, messages, wantCount)
			assert.Equal(t, "Kept", messages[0].Content)
			require.Len(t, messages[0].ToolCalls, 1)
			assert.Equal(t, wantSource, messages[1].ToolResults[0].Source)
		})
	}
}

func TestFxV2MalformedFrames(t *testing.T) {
	for _, tc := range []struct {
		name, tail, errContains string
		wantError               bool
	}{
		{"torn tail", `{"v":`, "", false},
		{"complete invalid tail", "{bad}\n", "", true},
		{"future version", `{"v":3,"kind":"item"}`, "", true},
		{"zero version", `{"v":0,"kind":"item"}`, "", true},
		{"oversized", strings.Repeat("x", maxLineSize+1) + "\n", "oversized fx log.jsonl frame", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := fxV2Log(t, fxV2Item("user", `{"text":"Before"}`))
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			require.NoError(t, err)
			_, err = f.WriteString(tc.tail)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			_, messages, err := parseFxV2Session(t.Context(), path, "")
			if tc.wantError {
				require.Error(t, err)
				if tc.errContains != "" {
					require.ErrorContains(t, err, tc.errContains)
				}
				return
			}
			require.NoError(t, err)
			require.Len(t, messages, 1)
		})
	}
}

func TestFxV2Usage(t *testing.T) {
	path := fxV2Log(t, fxV2Item("user", `{"text":"Hello"}`), `{"v":1,"kind":"set","key":"usage","value":{"input_tokens":1,"output_tokens":2}}`, `{"v":2,"kind":"set","key":"usage","value":{"input_tokens":100,"output_tokens":20,"cache_read_tokens":10,"cache_write_tokens":5,"reasoning_tokens":3}}`)
	session, _, err := parseFxV2Session(t.Context(), path, "")
	require.NoError(t, err)
	require.Len(t, session.UsageEvents, 1)
	event := session.UsageEvents[0]
	assert.Equal(t, 85, event.InputTokens)
	assert.Equal(t, 20, session.TotalOutputTokens)
	assert.Equal(t, 10, event.CacheReadInputTokens)
	assert.Equal(t, 5, event.CacheCreationInputTokens)
	assert.Equal(t, 3, event.ReasoningTokens)
	assert.True(t, session.FxMissingLegacyUsage)
	for _, value := range []string{`null`, `{}`, `[]`} {
		t.Run(value, func(t *testing.T) {
			path := fxV2Log(t, fxV2Item("user", `{"text":"Hello"}`), fmt.Sprintf(`{"v":1,"kind":"set","key":"usage","value":%s}`, value))
			session, messages, err := parseFxV2Session(t.Context(), path, "local")
			require.NoError(t, err)
			assert.Len(t, messages, 1)
			assert.Empty(t, session.UsageEvents)
			assert.False(t, session.HasTotalOutputTokens)
		})
	}
}

func TestFxV2LargeMessageBlob(t *testing.T) {
	for _, role := range []string{"user", "assistant"} {
		t.Run(role, func(t *testing.T) {
			hash := strings.Repeat("a", 64)
			path := fxV2Log(t, fxV2Item(role, fmt.Sprintf(`{"$blob":%q}`, hash)), fxV2Item("assistant", `{"text":"Reply"}`))
			body := strings.Repeat("x", maxPersistedToolResultSize+1)
			writeSourceFile(t, filepath.Join(filepath.Dir(path), "blobs", hash), `{"text":"`+body+`"}`)
			_, messages, err := parseFxV2Session(t.Context(), path, "")
			require.NoError(t, err)
			require.Len(t, messages, 2)
			assert.Equal(t, body, messages[0].Content)
		})
	}
}

func TestFxV2UsageModel(t *testing.T) {
	path := fxV2Log(t, fxV2Item("assistant", `{"text":"First","provider_replay":{"source":{"model":"first"}}}`), fxV2Item("assistant", `{"text":"Last","provider_replay":{"source":{"model":"last"}}}`), `{"v":1,"kind":"set","key":"usage","value":{"output_tokens":3}}`)
	session, _, err := parseFxV2Session(t.Context(), path, "")
	require.NoError(t, err)
	require.Len(t, session.UsageEvents, 1)
	assert.Equal(t, "last", session.UsageEvents[0].Model)
}

func TestFxV2BlobsAndMovedFiles(t *testing.T) {
	hash, mapHash, textHash := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	for _, mode := range []string{"native", "converted", "missing-map", "invalid-map", "oversize", "missing-blob"} {
		t.Run(mode, func(t *testing.T) {
			ref := "result-" + hash + ".txt"
			if mode == "converted" || mode == "missing-map" || mode == "invalid-map" {
				ref = "old.txt"
			}
			body := "Full tool output"
			path := fxV2Log(t, `{"v":1,"kind":"turn_started","turn":1}`, fxV2Item("assistant", fmt.Sprintf(`{"$blob":%q}`, textHash)), fxV2Item("tool_result", fmt.Sprintf(`{"call_id":"call","preview":"Full","stored_bytes":%d,"artifact_ref":%q}`, len(body), ref)), fmt.Sprintf(`{"v":1,"kind":"set","key":"moved_files","value":{"map":%q}}`, mapHash), fxV2Item("assistant", `{"text":"Later"}`))
			dir := filepath.Join(filepath.Dir(path), "blobs")
			writeSourceFile(t, filepath.Join(dir, textHash), `{"text":"Blob answer"}`)
			if mode != "missing-blob" {
				writeSourceFile(t, filepath.Join(dir, hash), body)
			}
			mapBody := fmt.Sprintf(`{"tool-results/old.txt":%q}`, hash)
			if mode == "invalid-map" {
				mapBody = `{"tool-results/old.txt":"../bad"}`
				writeSourceFile(t, filepath.Join(filepath.Dir(path), "bad"), body)
			}
			if mode != "missing-map" {
				writeSourceFile(t, filepath.Join(dir, mapHash), mapBody)
			}
			if mode == "oversize" {
				writeSourceFile(t, filepath.Join(dir, textHash), `{"text":"Blob answer"}`+strings.Repeat(" ", maxPersistedToolResultSize))
			}
			_, messages, err := parseFxV2Session(t.Context(), path, "")
			require.NoError(t, err)
			require.Len(t, messages, 3)
			assert.Equal(t, "Blob answer", messages[0].Content)
			result := messages[len(messages)-2].ToolResults[0]
			var output string
			require.NoError(t, json.Unmarshal([]byte(result.ContentRaw), &output))
			if mode == "native" || mode == "converted" || mode == "oversize" {
				assert.Equal(t, body, output)
			} else {
				assert.Equal(t, "Full", output)
			}
			assert.Equal(t, "Later", messages[len(messages)-1].Content)
		})
	}
}

func TestFxV2MetadataAndInterruption(t *testing.T) {
	path := fxV2Log(t, `{"v":1,"kind":"set","key":"title","value":"New title"}`, `{"v":1,"kind":"set","key":"workspace","value":"/example/new"}`, fxV2Item("interruption", `{"partial_text":"Partial"}`))
	session, messages, err := parseFxV2Session(t.Context(), path, "")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "Partial", messages[0].Content)
	assert.Equal(t, "New title", session.SessionName)
	assert.Equal(t, "/example/new", session.Cwd)
}

func TestFxV2CompactionSummary(t *testing.T) {
	for name, summary := range map[string]string{
		"string": `"Summary with \"quotes\"\nNext line"`,
		"object": `{"text":"Summary with \"quotes\"\nNext line"}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := fxV2Log(t,
				fxV2Item("user", `{"text":"Before"}`),
				fmt.Sprintf(`{"v":1,"kind":"compacted","data":{"summary":%s}}`, summary),
				fxV2Item("user", `{"text":"After"}`),
			)
			_, messages, err := parseFxV2Session(t.Context(), path, "")
			require.NoError(t, err)
			require.Len(t, messages, 3)
			assert.Equal(t, "Before", messages[0].Content)
			assert.Equal(t, RoleSystem, messages[1].Role)
			assert.True(t, messages[1].IsCompactBoundary)
			assert.Equal(t, "Summary with \"quotes\"\nNext line", messages[1].Content)
			assert.Equal(t, "After", messages[2].Content)
		})
	}
}

func TestFxV2CompactionSurvivesSupersededTurn(t *testing.T) {
	path := fxV2Log(t,
		`{"v":1,"kind":"turn_started","turn":1}`,
		fxV2Item("user", `{"text":"Discarded"}`),
		`{"v":1,"kind":"compacted","data":{"summary":"Kept summary"}}`,
		fxV2Item("superseded", `{}`),
		`{"v":1,"kind":"turn_started","turn":2}`,
		fxV2Item("user", `{"text":"Replacement"}`),
	)
	_, messages, err := parseFxV2Session(t.Context(), path, "")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.True(t, messages[0].IsCompactBoundary)
	assert.Equal(t, "Kept summary", messages[0].Content)
	assert.Equal(t, "Replacement", messages[1].Content)
}

func TestFxV2Fixture(t *testing.T) {
	session, messages, err := parseFxV2Session(t.Context(), filepath.Join("testdata", "fx", "v2", "child-v2", "log.jsonl"), "local")
	require.NoError(t, err)
	require.NotNil(t, session)
	require.Len(t, messages, 3)
	assert.Equal(t, "Project summary", session.SessionName)
	assert.Equal(t, "/example/project", session.Cwd)
	assert.Equal(t, "Summarize this project", messages[0].Content)
	require.Len(t, messages[1].ToolCalls, 1)
	require.Len(t, messages[2].ToolResults, 1)
	assert.Equal(t, `"Project documentation"`, messages[2].ToolResults[0].ContentRaw)
	assert.Empty(t, session.UsageEvents)
	assert.Equal(t, "fx:parent-v2", session.ParentSessionID)
	assert.Equal(t, RelSubagent, session.RelationshipType)
}

func TestFxV2CompanionChangesRefreshSource(t *testing.T) {
	hash := strings.Repeat("a", 64)
	path := fxV2Log(t, fxV2Item("assistant", fmt.Sprintf(`{"$blob":%q}`, hash)))
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	companion := filepath.Join(filepath.Dir(path), "blobs", hash)
	provider, ok := NewProvider(AgentFx, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	previous, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	for _, body := range []string{`{"text":"First"}`, `{"text":"Changed answer"}`, ""} {
		if body == "" {
			require.NoError(t, os.Remove(companion))
		} else {
			writeSourceFile(t, companion, body)
		}
		changed, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{Path: companion, EventKind: "write", WatchRoot: root})
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, path, changed[0].DisplayPath)
		current, err := provider.Fingerprint(t.Context(), sources[0])
		require.NoError(t, err)
		assert.NotEqual(t, previous.Hash, current.Hash)
		previous = current
		outcome, err := provider.Parse(t.Context(), ParseRequest{Source: sources[0]})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		if body == "" {
			assert.Empty(t, outcome.Results[0].Result.Messages)
		} else {
			require.Len(t, outcome.Results[0].Result.Messages, 1)
			assert.Equal(t, gjson.Get(body, "text").String(), outcome.Results[0].Result.Messages[0].Content)
		}
	}
}

func TestFxV2ContinuedTurns(t *testing.T) {
	for _, extends := range []bool{false, true} {
		for _, superseded := range []bool{false, true} {
			t.Run(fmt.Sprintf("extends=%t/superseded=%t", extends, superseded), func(t *testing.T) {
				lines := []string{
					`{"v":1,"kind":"turn_started","turn":1}`,
					fxV2Item("user", `{"text":"Hello"}`),
					fxV2Item("assistant", `{"text":"First"}`),
					fxV2Item("turn_yielded", `{}`),
					`{"v":1,"kind":"turn_started","turn":2}`,
					fxV2Item("turn_continued", fmt.Sprintf(`{"extends":%t}`, extends)),
					fxV2Item("user", `{"text":"Hello"}`),
				}
				if !extends {
					lines = append(lines, fxV2Item("assistant", `{"text":"First"}`))
				}
				lines = append(lines, fxV2Item("assistant", `{"text":"Second"}`))
				if superseded {
					lines = append(lines, fxV2Item("superseded", `{}`))
				}
				session, messages, err := parseFxV2Session(t.Context(), fxV2Log(t, lines...), "")
				require.NoError(t, err)
				want := []string{"Hello", "First"}
				if !superseded {
					want = append(want, "Second")
				}
				require.Len(t, messages, len(want))
				for i := range want {
					assert.Equal(t, want[i], messages[i].Content)
				}
				assert.Equal(t, 1, session.UserMessageCount)
			})
		}
	}
}

func TestFxV2ExtendedIdenticalReply(t *testing.T) {
	path := fxV2Log(t,
		`{"v":1,"kind":"turn_started","turn":1}`,
		fxV2Item("user", `{"text":"Hello"}`),
		fxV2Item("assistant", `{"text":"Same"}`),
		fxV2Item("turn_yielded", `{}`),
		`{"v":1,"kind":"turn_started","turn":2}`,
		fxV2Item("turn_continued", `{"extends":true}`),
		fxV2Item("user", `{"text":"Hello"}`),
		fxV2Item("assistant", `{"text":"Same"}`),
		fxV2Item("user", `{"text":"Next"}`),
	)
	_, messages, err := parseFxV2Session(t.Context(), path, "")
	require.NoError(t, err)
	require.Len(t, messages, 4)
	assert.Equal(t, "Same", messages[1].Content)
	assert.Equal(t, "Same", messages[2].Content)
	assert.Equal(t, "Next", messages[3].Content)
}

func TestFxV2CopyAfterExtendedTurn(t *testing.T) {
	call := fxV2Item("tool_call", `{"call_id":"read","tool_name":"read_file","arguments_json":"{}","argument_integrity":"valid","final_identity":"valid"}`)
	result := fxV2Item("tool_result", `{"call_id":"read","tool_name":"read_file","status":"success","preview":"abc","stored_bytes":3,"output_bytes":3,"provider_native":false,"completeness":"complete"}`)
	lines := []string{
		`{"v":1,"kind":"turn_started","turn":1}`,
		fxV2Item("user", `{"text":"Hello"}`), call, result, fxV2Item("turn_yielded", `{}`),
		`{"v":1,"kind":"turn_started","turn":2}`,
		fxV2Item("turn_continued", `{"extends":true}`), fxV2Item("user", `{"text":"Hello"}`), fxV2Item("assistant", `{"text":"First"}`), fxV2Item("turn_yielded", `{}`),
		`{"v":1,"kind":"turn_started","turn":3}`,
		fxV2Item("turn_continued", `{}`), fxV2Item("user", `{"text":"Hello"}`), call, result, fxV2Item("assistant", `{"text":"First"}`), fxV2Item("assistant", `{"text":"Second"}`),
	}
	for _, superseded := range []bool{false, true} {
		t.Run(strconv.FormatBool(superseded), func(t *testing.T) {
			frames := append([]string(nil), lines...)
			if superseded {
				frames = append(frames, fxV2Item("superseded", `{}`))
			}
			session, messages, err := parseFxV2Session(t.Context(), fxV2Log(t, frames...), "")
			require.NoError(t, err)
			want := 5
			if superseded {
				want = 4
			}
			require.Len(t, messages, want)
			assert.Equal(t, 1, session.UserMessageCount)
			require.Len(t, messages[1].ToolCalls, 1)
			require.Len(t, messages[2].ToolResults, 1)
			assert.Equal(t, FXCompleteFileResultSourcePrefix+"read_file", messages[2].ToolResults[0].Source)
			assert.Equal(t, "First", messages[3].Content)
		})
	}
}

func TestFxV2IncompleteCopyRetainsStoppedTurn(t *testing.T) {
	lines := []string{
		`{"v":1,"kind":"turn_started","turn":1}`,
		fxV2Item("user", `{"text":"Hello"}`), fxV2Item("assistant", `{"text":"First"}`), fxV2Item("assistant", `{"text":"Second"}`), fxV2Item("turn_yielded", `{}`),
		`{"v":1,"kind":"turn_started","turn":2}`,
		fxV2Item("turn_continued", `{}`), fxV2Item("user", `{"text":"Hello"}`), fxV2Item("assistant", `{"text":"First"}`),
	}
	_, messages, err := parseFxV2Session(t.Context(), fxV2Log(t, lines...), "")
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "Second", messages[2].Content)
}

func TestFxV2ContinuationMismatchKeepsStoppedTurn(t *testing.T) {
	lines := []string{
		`{"v":1,"kind":"turn_started","turn":1}`,
		fxV2Item("user", `{"text":"Hello"}`), fxV2Item("assistant", `{"text":"First"}`), fxV2Item("turn_yielded", `{}`),
		`{"v":1,"kind":"turn_started","turn":2}`,
		fxV2Item("turn_continued", `{}`), fxV2Item("user", `{"text":"Hello"}`), fxV2Item("assistant", `{"text":"Different"}`),
	}
	_, messages, err := parseFxV2Session(t.Context(), fxV2Log(t, lines...), "")
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "First", messages[1].Content)
	assert.Equal(t, "Different", messages[2].Content)
}
