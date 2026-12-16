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
	for _, logUsage := range []bool{false, true} {
		t.Run(strconv.FormatBool(logUsage), func(t *testing.T) {
			lines := []string{fxV2Item("user", `{"text":"Hello"}`)}
			if logUsage {
				lines = append(lines, `{"v":1,"kind":"set","key":"usage","value":{"input_tokens":1,"output_tokens":2}}`, `{"v":2,"kind":"set","key":"usage","value":{"input_tokens":100,"output_tokens":20,"cache_read_tokens":10,"cache_write_tokens":5,"reasoning_tokens":3,"future_field":1}}`)
			}
			path := fxV2Log(t, lines...)
			root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
			if !logUsage {
				writeSourceFile(t, filepath.Join(root, "session-a", "usage-v2.json"), `{"session_id":"session-a","snapshot":{"billing":"complete","models":[{"model":"example-model","input_tokens":50,"output_tokens":7,"total_cost":0.25}]}}`)
			}
			session, _, err := parseFxV2Session(t.Context(), path, "")
			require.NoError(t, err)
			require.NotEmpty(t, session.UsageEvents)
			require.Len(t, session.UsageEvents, 1)
			event := session.UsageEvents[len(session.UsageEvents)-1]
			assert.True(t, session.HasTotalOutputTokens)
			if logUsage {
				assert.Equal(t, 85, event.InputTokens)
				assert.Equal(t, 20, session.TotalOutputTokens)
				assert.Equal(t, 10, event.CacheReadInputTokens)
				assert.Equal(t, 5, event.CacheCreationInputTokens)
				assert.Equal(t, 3, event.ReasoningTokens)
				assert.Equal(t, "2025-01-01T00:00:04Z", event.OccurredAt)
			} else {
				assert.Equal(t, "example-model", event.Model)
				assert.Equal(t, 50, event.InputTokens)
				assert.Equal(t, 7, session.TotalOutputTokens)
				require.NotNil(t, event.Cost)
			}
		})
	}
	for _, value := range []string{`null`, `{}`, `[]`} {
		t.Run(value, func(t *testing.T) {
			path := fxV2Log(t, fxV2Item("user", `{"text":"Hello"}`), fmt.Sprintf(`{"v":1,"kind":"set","key":"usage","value":%s}`, value))
			session, messages, err := parseFxV2Session(t.Context(), path, "local")
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Len(t, messages, 1)
			assert.Empty(t, session.UsageEvents)
			assert.False(t, session.HasTotalOutputTokens)
		})
	}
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
			if mode == "oversize" {
				require.Len(t, messages, 2)
			} else {
				require.Len(t, messages, 3)
				assert.Equal(t, "Blob answer", messages[0].Content)
			}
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

func TestFxV2CopyContinuationAfterExtension(t *testing.T) {
	lines := []string{
		fxV2Item("assistant", `{"text":"Earlier"}`),
		`{"v":1,"kind":"turn_started","turn":1}`,
		fxV2Item("user", `{"text":"Hello"}`),
		fxV2Item("assistant", `{"text":"First"}`),
		fxV2Item("turn_yielded", `{}`),
		`{"v":1,"kind":"turn_started","turn":2}`,
		fxV2Item("turn_continued", `{"extends":true}`),
		fxV2Item("assistant", `{"text":"Second"}`),
		fxV2Item("turn_yielded", `{}`),
		`{"v":1,"kind":"turn_started","turn":3}`,
		fxV2Item("turn_continued", `{"extends":false}`),
		fxV2Item("user", `{"text":"Hello"}`),
		fxV2Item("assistant", `{"text":"First"}`),
		fxV2Item("assistant", `{"text":"Second"}`),
		fxV2Item("assistant", `{"text":"Final"}`),
	}
	_, messages, err := parseFxV2Session(t.Context(), fxV2Log(t, lines[:9]...), "")
	require.NoError(t, err)
	require.Len(t, messages, 4)
	assert.Equal(t, "Second", messages[3].Content)
	session, messages, err := parseFxV2Session(t.Context(), fxV2Log(t, lines...), "")
	require.NoError(t, err)
	require.Len(t, messages, 5)
	for i, want := range []string{"Earlier", "Hello", "First", "Second", "Final"} {
		assert.Equal(t, want, messages[i].Content)
	}
	assert.Equal(t, 1, session.UserMessageCount)
}

func TestFxV2SupersededContinuationKeepsStoppedTurn(t *testing.T) {
	for _, extends := range []bool{false, true} {
		t.Run(strconv.FormatBool(extends), func(t *testing.T) {
			lines := []string{
				`{"v":1,"kind":"turn_started","turn":1}`,
				fxV2Item("user", `{"text":"Hello"}`),
				fxV2Item("assistant", `{"text":"Partial answer"}`),
				fxV2Item("turn_yielded", `{}`),
				`{"v":1,"kind":"turn_started","turn":2}`,
				fxV2Item("turn_continued", fmt.Sprintf(`{"extends":%t}`, extends)),
			}
			if !extends {
				lines = append(lines, fxV2Item("user", `{"text":"Hello"}`), fxV2Item("assistant", `{"text":"Partial answer"}`))
			}
			lines = append(lines, fxV2Item("assistant", `{"text":"Abandoned continuation"}`), fxV2Item("superseded", `{}`))
			path := fxV2Log(t, lines...)
			session, messages, err := parseFxV2Session(t.Context(), path, "")
			require.NoError(t, err)
			require.Len(t, messages, 2)
			assert.Equal(t, "Hello", messages[0].Content)
			assert.Equal(t, "Partial answer", messages[1].Content)
			assert.Equal(t, 1, session.UserMessageCount)

			lines = append(lines,
				`{"v":1,"kind":"turn_started","turn":3}`,
				fxV2Item("turn_continued", `{"extends":true}`),
				fxV2Item("assistant", `{"text":"Finished answer"}`),
				fxV2Item("turn_end", `{}`),
			)
			fxV2WriteLog(t, path, lines)
			session, messages, err = parseFxV2Session(t.Context(), path, "")
			require.NoError(t, err)
			require.Len(t, messages, 3)
			assert.Equal(t, "Hello", messages[0].Content)
			assert.Equal(t, "Partial answer", messages[1].Content)
			assert.Equal(t, "Finished answer", messages[2].Content)
			assert.Equal(t, 1, session.UserMessageCount)
		})
	}
}

func TestFxV2SupersededContinuationRestoresEarlierAssistantCalls(t *testing.T) {
	call := fxV2Item("tool_call", `{"call_id":"read","tool_name":"read_file","arguments_json":"{}","argument_integrity":"valid","final_identity":"valid"}`)
	result := fxV2Item("tool_result", `{"call_id":"read","tool_name":"read_file","status":"success","preview":"abc","stored_bytes":3,"output_bytes":3,"provider_native":false,"completeness":"complete"}`)
	lines := []string{
		fxV2Item("assistant", `{"text":"Earlier"}`),
		`{"v":1,"kind":"turn_started","turn":1}`, call, result,
		`{"v":1,"kind":"turn_started","turn":2}`,
		fxV2Item("turn_continued", `{"extends":false}`),
		call, result,
	}
	for _, superseded := range []bool{false, true} {
		t.Run(strconv.FormatBool(superseded), func(t *testing.T) {
			frames := append([]string(nil), lines...)
			if superseded {
				frames = append(frames, fxV2Item("superseded", `{}`))
			}
			_, messages, err := parseFxV2Session(t.Context(), fxV2Log(t, frames...), "")
			require.NoError(t, err)
			require.Len(t, messages, 2)
			require.Len(t, messages[0].ToolCalls, 1)
			assert.Equal(t, "read", messages[0].ToolCalls[0].ToolUseID)
			require.Len(t, messages[1].ToolResults, 1)
			assert.Equal(t, FXCompleteFileResultSourcePrefix+"read_file", messages[1].ToolResults[0].Source)
		})
	}
	t.Run("restore calls after replay", func(t *testing.T) {
		toolCall := func(id string) string {
			return fxV2Item("tool_call", fmt.Sprintf(`{"call_id":%q,"tool_name":"read_file","arguments_json":"{}","argument_integrity":"valid","final_identity":"valid"}`, id))
		}
		_, messages, err := parseFxV2Session(t.Context(), fxV2Log(t,
			fxV2Item("assistant", `{"text":"Earlier"}`),
			toolCall("one"), toolCall("two"), toolCall("three"),
			`{"v":1,"kind":"turn_started","turn":1}`, toolCall("original"),
			`{"v":1,"kind":"turn_started","turn":2}`,
			fxV2Item("turn_continued", `{"extends":false}`), toolCall("replacement"),
			fxV2Item("superseded", `{}`),
		), "")
		require.NoError(t, err)
		require.Len(t, messages, 1)
		require.Len(t, messages[0].ToolCalls, 4)
		assert.Equal(t, "original", messages[0].ToolCalls[3].ToolUseID)
	})
}

func TestFxV2LegacyUsageDisappears(t *testing.T) {
	path := fxV2Log(t, fxV2Item("user", `{"text":"Hello"}`), `{"v":1,"kind":"set","key":"usage","value":{"output_tokens":2}}`)
	session, messages, err := parseFxV2Session(t.Context(), path, "")
	require.NoError(t, err)
	assert.True(t, session.FxMissingLegacyUsage)
	require.Len(t, session.UsageEvents, 1)
	assert.Equal(t, 2, session.UsageEvents[0].OutputTokens)
	require.Len(t, messages, 1)
	assert.Equal(t, "Hello", messages[0].Content)
}

func TestFxV2CompanionChangesRefreshSource(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name   string
		blob   bool
		bodies []string
	}{
		{"legacy usage", false, []string{`{"snapshot":{"models":[{"model":"test","output_tokens":5}]}}`, `{"snapshot":{"models":[{"model":"test","output_tokens":9}]}}`, ""}},
		{"blob", true, []string{`{"text":"First"}`, `{"text":"Changed answer"}`, ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := fxV2Log(t, fxV2Item("assistant", fmt.Sprintf(`{"$blob":%q}`, hash)))
			root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
			companion := filepath.Join(root, "session-a", "usage-v2.json")
			if tc.blob {
				companion = filepath.Join(filepath.Dir(path), "blobs", hash)
			}
			provider, ok := NewProvider(AgentFx, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			previous, err := provider.Fingerprint(t.Context(), sources[0])
			require.NoError(t, err)
			for _, body := range tc.bodies {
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
				if tc.blob {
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
		})
	}
}
