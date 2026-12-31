package fx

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
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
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
	testkit.WriteSourceFile(t, path, strings.Join(lines, "\n")+"\n")
}

func fxV2Item(turn int, kind, data string) string {
	return fmt.Sprintf(`{"v":1,"kind":"item","turn":%d,"type":%q,"data":%s}`, turn, kind, data)
}

func TestFxV2Discovery(t *testing.T) {
	t.Parallel()
	path := fxV2Log(t, fxV2Item(1, "user", `{"text":"Hello"}`))
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	testkit.WriteSourceFile(t, filepath.Join(root, "session-a", "events.jsonl"), `{}`)
	testkit.WriteSourceFile(t, filepath.Join(root, "v2", "index.jsonl"), `{}`)
	provider, ok := newTestProvider(parser.AgentFx, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, path, sources[0].DisplayPath)
	testkit.WriteSourceFile(t, filepath.Join(root, "unrelated", "events.jsonl"), `{}`)
	p := provider.(*fxSessionProvider)
	lookupSources := p.Sources.(sourceset.JSONLSourceSet)
	descend := lookupSources.Options.DescendPath
	lookupSources.Options.DescendPath = func(root, path string) bool {
		assert.NotEqual(t, "unrelated", filepath.Base(path), "ID lookup must not enumerate unrelated sessions")
		return descend(root, path)
	}
	p.Sources = lookupSources

	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{FullSessionID: "fx:session-a", StoredFilePath: filepath.Join(root, "session-a", "events.jsonl"), RequireFreshSource: true})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, path, source.DisplayPath)
}

func TestFxV2SupersededTurn(t *testing.T) {
	call := fxV2Item(1, "tool_call", `{"call_id":"read","tool_name":"read_file","arguments_json":"{}","argument_integrity":"valid","final_identity":"valid"}`)
	result := fxV2Item(1, "tool_result", `{"call_id":"read","tool_name":"read_file","status":"success","preview":"abc","stored_bytes":3,"output_bytes":3,"provider_native":false,"completeness":"complete"}`)
	for _, repeated := range []bool{false, true} {
		t.Run(strconv.FormatBool(repeated), func(t *testing.T) {
			lines := []string{fxV2Item(1, "assistant", `{"text":"Kept"}`), `{"v":1,"kind":"turn_started","turn":1}`, call, result, fxV2Item(1, "superseded", `{}`), fxV2Item(1, "assistant", `{"text":"Stale"}`), `{"v":1,"kind":"turn_started","turn":2}`, call, result}
			wantCount := 2
			wantSource := parser.FXCompleteFileResultSourcePrefix + "read_file"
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
		{"oversized", strings.Repeat("x", parser.MaxLineSize+1) + "\n", "oversized fx log.jsonl frame", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := fxV2Log(t, fxV2Item(1, "user", `{"text":"Before"}`))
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
	path := fxV2Log(t, fxV2Item(1, "user", `{"text":"Hello"}`), `{"v":1,"kind":"set","key":"usage","value":{"input_tokens":1,"output_tokens":2}}`, `{"v":2,"kind":"set","key":"usage","value":{"input_tokens":100,"output_tokens":20,"cache_read_tokens":10,"cache_write_tokens":5,"reasoning_tokens":3}}`)
	session, _, err := parseFxV2Session(t.Context(), path, "")
	require.NoError(t, err)
	require.Len(t, session.UsageEvents, 1)
	event := session.UsageEvents[0]
	assert.Equal(t, 85, event.InputTokens)
	assert.Equal(t, 20, session.TotalOutputTokens)
	assert.Equal(t, 10, event.CacheReadInputTokens)
	assert.Equal(t, 5, event.CacheCreationInputTokens)
	assert.Equal(t, 3, event.ReasoningTokens)

	path = fxV2Log(t, fxV2Item(1, "user", `{"text":"Hello"}`), `{"v":1,"kind":"set","key":"usage","value":{"output_tokens":3}}`, `{"v":1,"kind":"set","key":"usage","value":null}`)
	session, _, err = parseFxV2Session(t.Context(), path, "")
	require.NoError(t, err)
	assert.Empty(t, session.UsageEvents)
	assert.False(t, session.HasTotalOutputTokens)
	for _, value := range []string{`null`, `{}`, `[]`} {
		t.Run(value, func(t *testing.T) {
			path := fxV2Log(t, fxV2Item(1, "user", `{"text":"Hello"}`), fmt.Sprintf(`{"v":1,"kind":"set","key":"usage","value":%s}`, value))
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
			path := fxV2Log(t, fxV2Item(1, role, fmt.Sprintf(`{"$blob":%q}`, hash)), fxV2Item(1, "assistant", `{"text":"Reply"}`))
			body := strings.Repeat("x", parser.MaxPersistedToolResultSize+1)
			testkit.WriteSourceFile(t, filepath.Join(filepath.Dir(path), "blobs", hash), `{"text":"`+body+`"}`)
			_, messages, err := parseFxV2Session(t.Context(), path, "")
			require.NoError(t, err)
			require.Len(t, messages, 2)
			assert.Equal(t, body, messages[0].Content)
		})
	}
}

func TestFxV2UsageModel(t *testing.T) {
	t.Parallel()
	path := fxV2Log(t, fxV2Item(1, "assistant", `{"text":"First","provider_replay":{"source":{"model":"first"}}}`), fxV2Item(1, "assistant", `{"text":"Last","provider_replay":{"source":{"model":"last"}}}`), `{"v":1,"kind":"set","key":"usage","value":{"input_tokens":10,"output_tokens":3}}`)
	session, _, err := parseFxV2Session(t.Context(), path, "")
	require.NoError(t, err)
	require.Len(t, session.UsageEvents, 1)
	assert.Equal(t, "<unknown>", session.UsageEvents[0].Model)
	assert.Equal(t, 10, session.UsageEvents[0].InputTokens)
	assert.Equal(t, 3, session.UsageEvents[0].OutputTokens)
}

func TestFxV2BlobsAndMovedFiles(t *testing.T) {
	hash, mapHash := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, mode := range []string{"native", "converted", "missing-map", "invalid-map", "missing-blob"} {
		t.Run(mode, func(t *testing.T) {
			ref := "result-" + hash + ".txt"
			if mode == "converted" || mode == "missing-map" || mode == "invalid-map" {
				ref = "old.txt"
			}
			body := "Full tool output"
			path := fxV2Log(t, `{"v":1,"kind":"turn_started","turn":1}`, fxV2Item(1, "tool_result", fmt.Sprintf(`{"call_id":"call","preview":"Full","stored_bytes":%d,"artifact_ref":%q}`, len(body), ref)), fmt.Sprintf(`{"v":1,"kind":"set","key":"moved_files","value":{"map":%q}}`, mapHash), fxV2Item(1, "assistant", `{"text":"Later"}`))
			dir := filepath.Join(filepath.Dir(path), "blobs")
			if mode != "missing-blob" {
				testkit.WriteSourceFile(t, filepath.Join(dir, hash), body)
			}
			mapBody := fmt.Sprintf(`{"tool-results/old.txt":%q}`, hash)
			if mode == "invalid-map" {
				mapBody = `{"tool-results/old.txt":"../bad"}`
				testkit.WriteSourceFile(t, filepath.Join(filepath.Dir(path), "bad"), body)
			}
			if mode != "missing-map" {
				testkit.WriteSourceFile(t, filepath.Join(dir, mapHash), mapBody)
			}
			_, messages, err := parseFxV2Session(t.Context(), path, "")
			require.NoError(t, err)
			result := messages[len(messages)-2].ToolResults[0]
			var output string
			require.NoError(t, json.Unmarshal([]byte(result.ContentRaw), &output))
			if mode == "native" || mode == "converted" {
				assert.Equal(t, body, output)
			} else {
				assert.Equal(t, "Full", output)
			}
			assert.Equal(t, "Later", messages[len(messages)-1].Content)
		})
	}
}

func TestFxV2MetadataAndInterruption(t *testing.T) {
	t.Parallel()
	path := fxV2Log(t, `{"v":1,"kind":"set","key":"title","value":"New title"}`, `{"v":1,"kind":"set","key":"workspace","value":"/example/new"}`, fxV2Item(1, "interruption", `{"partial_text":"Partial"}`))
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
				fxV2Item(1, "user", `{"text":"Before"}`),
				fmt.Sprintf(`{"v":1,"kind":"compacted","data":{"summary":%s}}`, summary),
				fxV2Item(1, "user", `{"text":"After"}`),
			)
			_, messages, err := parseFxV2Session(t.Context(), path, "")
			require.NoError(t, err)
			require.Len(t, messages, 3)
			assert.Equal(t, "Before", messages[0].Content)
			assert.Equal(t, parser.RoleSystem, messages[1].Role)
			assert.True(t, messages[1].IsCompactBoundary)
			assert.Equal(t, "Summary with \"quotes\"\nNext line", messages[1].Content)
			assert.Equal(t, "After", messages[2].Content)
		})
	}
}

func TestFxV2CompactionSurvivesSupersededTurn(t *testing.T) {
	t.Parallel()
	path := fxV2Log(t,
		`{"v":1,"kind":"turn_started","turn":1}`,
		fxV2Item(1, "user", `{"text":"Discarded"}`),
		`{"v":1,"kind":"compacted","data":{"summary":"Kept summary"}}`,
		fxV2Item(1, "superseded", `{}`),
		`{"v":1,"kind":"turn_started","turn":2}`,
		fxV2Item(2, "user", `{"text":"Replacement"}`),
	)
	_, messages, err := parseFxV2Session(t.Context(), path, "")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.True(t, messages[0].IsCompactBoundary)
	assert.Equal(t, "Kept summary", messages[0].Content)
	assert.Equal(t, "Replacement", messages[1].Content)
}

func TestFxV2Fixture(t *testing.T) {
	t.Parallel()
	session, messages, err := parseFxV2Session(t.Context(), filepath.Join("..", "testdata", "fx", "v2", "child-v2", "log.jsonl"), "local")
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
	assert.Equal(t, parser.RelSubagent, session.RelationshipType)
}

func TestFxV2CompanionChangesRefreshSource(t *testing.T) {
	t.Parallel()
	hash := strings.Repeat("a", 64)
	path := fxV2Log(t, fxV2Item(1, "assistant", fmt.Sprintf(`{"$blob":%q}`, hash)))
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	companion := filepath.Join(filepath.Dir(path), "blobs", hash)
	provider, ok := newTestProvider(parser.AgentFx, parser.ProviderConfig{Roots: []string{root}})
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
			testkit.WriteSourceFile(t, companion, body)
		}
		changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: companion, EventKind: "write", WatchRoot: root})
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, path, changed[0].DisplayPath)
		current, err := provider.Fingerprint(t.Context(), sources[0])
		require.NoError(t, err)
		assert.NotEqual(t, previous.Hash, current.Hash)
		previous = current
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
		if body == "" {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			require.Len(t, outcome.Results[0].Result.Messages, 1)
			assert.Equal(t, gjson.Get(body, "text").String(), outcome.Results[0].Result.Messages[0].Content)
		}
	}
}

func TestFxV2LegacyUsageRefresh(t *testing.T) {
	t.Parallel()
	path := fxV2Log(t, fxV2Item(1, "user", `{"text":"Hello"}`))
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	usage := filepath.Join(root, "session-a", "usage-v2.json")
	provider, ok := newTestProvider(parser.AgentFx, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	previous, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	for _, tokens := range []int{5, 9} {
		testkit.WriteSourceFile(t, usage, fmt.Sprintf(`{"snapshot":{"models":[{"model":"test","input_tokens":%d}]}}`, tokens))
		changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: usage, EventKind: "write", WatchRoot: root})
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, path, changed[0].DisplayPath)
		current, err := provider.Fingerprint(t.Context(), sources[0])
		require.NoError(t, err)
		assert.NotEqual(t, previous.Hash, current.Hash)
		previous = current
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		require.Len(t, outcome.Results[0].Result.UsageEvents, 1)
		assert.Equal(t, tokens, outcome.Results[0].Result.UsageEvents[0].InputTokens)
	}
}

func TestFxV2ContinuedTurns(t *testing.T) {
	call := fxV2Item(1, "tool_call", `{"call_id":"read","tool_name":"read_file","arguments_json":"{}","argument_integrity":"valid","final_identity":"valid"}`)
	result := fxV2Item(1, "tool_result", `{"call_id":"read","tool_name":"read_file","status":"success","preview":"abc","stored_bytes":3,"output_bytes":3,"provider_native":false,"completeness":"complete"}`)
	user := fxV2Item(1, "user", `{"text":"Hello"}`)
	first := fxV2Item(1, "assistant", `{"text":"First"}`)
	second := fxV2Item(1, "assistant", `{"text":"Second"}`)
	yielded := fxV2Item(1, "turn_yielded", `{}`)
	start1, start2, start3 := `{"v":1,"kind":"turn_started","turn":1}`, `{"v":1,"kind":"turn_started","turn":2}`, `{"v":1,"kind":"turn_started","turn":3}`
	copyTurn := fxV2Item(1, "turn_continued", `{}`)
	extend := fxV2Item(1, "turn_continued", `{"extends":true}`)
	same := fxV2Item(1, "assistant", `{"text":"Same"}`)
	for _, tc := range []struct {
		name  string
		lines []string
		want  []string
		tools bool
	}{
		{"copy", []string{start1, user, first, yielded, start2, copyTurn, user, first, second}, []string{"Hello", "First", "Second"}, false},
		{"extended identical reply", []string{start1, user, same, yielded, start2, extend, user, same, fxV2Item(1, "user", `{"text":"Next"}`)}, []string{"Hello", "Same", "Same", "Next"}, false},
		{"incomplete copy", []string{start1, user, first, second, yielded, start2, copyTurn, user, first}, []string{"Hello", "First"}, false},
		{"mismatch", []string{start1, user, first, yielded, start2, copyTurn, user, fxV2Item(1, "assistant", `{"text":"Different"}`)}, []string{"Hello", "Different"}, false},
		{"superseded copy", []string{start1, user, first, yielded, start2, copyTurn, user, second, fxV2Item(1, "superseded", `{}`)}, []string{"Hello", "First"}, false},
		{"copy after superseded copy", []string{start1, user, first, yielded, start2, copyTurn, user, second, fxV2Item(1, "superseded", `{}`), start3, copyTurn, user, second}, []string{"Hello", "Second"}, false},
		{"copy after extended turn", []string{start1, user, call, result, yielded, start2, extend, user, first, yielded, start3, copyTurn, user, call, result, first, second}, []string{"Hello", "", "", "First", "Second"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := 1
			for i, line := range tc.lines {
				if strings.Contains(line, `"kind":"turn_started"`) {
					turn = int(gjson.Get(line, "turn").Int())
				} else {
					tc.lines[i] = strings.Replace(line, `"turn":1,`, fmt.Sprintf(`"turn":%d,`, turn), 1)
				}
			}
			session, messages, err := parseFxV2Session(t.Context(), fxV2Log(t, tc.lines...), "")
			require.NoError(t, err)
			require.Len(t, messages, len(tc.want))
			for i, want := range tc.want {
				assert.Equal(t, want, messages[i].Content)
			}
			if tc.name == "copy" {
				assert.Equal(t, 1, session.UserMessageCount)
			}
			if tc.tools {
				assert.Equal(t, 1, session.UserMessageCount)
				require.Len(t, messages[1].ToolCalls, 1)
				require.Len(t, messages[2].ToolResults, 1)
				assert.Equal(t, parser.FXCompleteFileResultSourcePrefix+"read_file", messages[2].ToolResults[0].Source)
			}
		})
	}
}

func TestFxV2ContinuedCopyReplacesToolResult(t *testing.T) {
	t.Parallel()
	path := fxV2Log(t,
		`{"v":1,"kind":"turn_started","turn":1}`,
		fxV2Item(1, "user", `{"text":"Hello"}`),
		fxV2Item(1, "tool_result", `{"call_id":"read","preview":"old"}`),
		fxV2Item(1, "turn_yielded", `{}`),
		`{"v":1,"kind":"turn_started","turn":2}`,
		fxV2Item(2, "turn_continued", `{}`),
		fxV2Item(2, "user", `{"text":"Hello"}`),
		fxV2Item(2, "tool_result", `{"call_id":"read","preview":"new"}`),
	)
	_, messages, err := parseFxV2Session(t.Context(), path, "")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Len(t, messages[1].ToolResults, 1)
	assert.Equal(t, `"new"`, messages[1].ToolResults[0].ContentRaw)
}
