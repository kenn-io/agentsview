package codex

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func codexUsageRecordLine(t *testing.T, ts, responseID string, input, cached, output, reasoning, total int) string {
	t.Helper()
	return mustCodexLine(t, map[string]any{
		"type":      "token_usage_record",
		"timestamp": ts,
		"payload": map[string]any{
			"response_id": responseID,
			"usage": map[string]int{
				"input_tokens": input, "cached_input_tokens": cached,
				"output_tokens": output, "reasoning_output_tokens": reasoning,
				"total_tokens": total,
			},
		},
	})
}

// codexUsageRecordLineWithThreadTotal writes a token_usage_record that, like
// current Codex, also states the thread's cumulative total_tokens.
func codexUsageRecordLineWithThreadTotal(t *testing.T, ts, responseID string, threadTotal, input, cached, output, reasoning, total int) string {
	t.Helper()
	return mustCodexLine(t, map[string]any{
		"type":      "token_usage_record",
		"timestamp": ts,
		"payload": map[string]any{
			"response_id": responseID,
			"usage": map[string]int{
				"input_tokens": input, "cached_input_tokens": cached,
				"output_tokens": output, "reasoning_output_tokens": reasoning,
				"total_tokens": total,
			},
			"thread_token_usage": map[string]int{"total_tokens": threadTotal},
		},
	})
}

func codexUsageCountLine(t *testing.T, ts string, input, cached, output, reasoning, total int) string {
	t.Helper()
	return codexUsageCountLineWithCumulative(t, ts, 1, input, cached, output, reasoning, total)
}

// codexUsageCountLineWithCumulative writes a token_count whose cumulative
// totals are the per-call counters multiplied by calls.
func codexUsageCountLineWithCumulative(t *testing.T, ts string, calls, input, cached, output, reasoning, total int) string {
	t.Helper()
	usage := map[string]int{
		"input_tokens": input, "cached_input_tokens": cached,
		"output_tokens": output, "reasoning_output_tokens": reasoning,
		"total_tokens": total,
	}
	cumulative := map[string]int{}
	for key, value := range usage {
		cumulative[key] = value * calls
	}
	return mustCodexLine(t, map[string]any{
		"type": "event_msg", "timestamp": ts,
		"payload": map[string]any{
			"type": "token_count",
			"info": map[string]any{
				"last_token_usage": usage, "total_token_usage": cumulative,
				"model_context_window": 272000,
			},
		},
	})
}

func codexUsageFixture(t *testing.T, rows ...string) string {
	t.Helper()
	base := []string{
		testjsonl.CodexSessionMetaJSON("usage-record", "/workspace/project", "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
	}
	return testjsonl.JoinJSONL(append(base, rows...)...)
}

func TestCodexTokenUsageRecordAndMirror(t *testing.T) {
	const usage = `{"input_tokens":60,"output_tokens":12,"cache_read_input_tokens":40,"reasoning_tokens":5}`
	for _, tc := range []struct {
		name string
		rows string
		want int
	}{
		{
			name: "record mirror counts once",
			rows: testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
				codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
				codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112),
			),
			want: 1,
		},
		{name: "count-only later turn with same counters counts after mirror expires", rows: testjsonl.JoinJSONL(
			testjsonl.CodexMsgJSON("assistant", "first", testkit.TimeEarlyS5),
			codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
			codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112),
			testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeLateS5),
			testjsonl.CodexMsgJSON("assistant", "second", testkit.TimeLateS5),
			codexUsageCountLineWithCumulative(t, testkit.TimeLateS5, 2, 100, 40, 12, 5, 112),
		), want: 2},
		{name: "record mirror after intervening transcript lines counts once", rows: testjsonl.JoinJSONL(
			testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
			codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
			testjsonl.CodexFunctionCallOutputJSON("call-1", "ok", testkit.TimeLate),
			codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112),
		), want: 1},
		{
			name: "lone record counts",
			rows: testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
				codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
			),
			want: 1,
		},
		{
			name: "record repeats dedupe",
			rows: testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
				codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
				codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
			),
			want: 1,
		},
		{
			name: "record repeats without response id dedupe",
			rows: testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
				codexUsageRecordLine(t, testkit.TimeLate, "", 100, 40, 12, 5, 112),
				codexUsageRecordLine(t, testkit.TimeLate, "", 100, 40, 12, 5, 112),
			),
			want: 1,
		},
		{
			name: "record repeats after its mirror dedupe",
			rows: testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
				codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
				codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112),
				codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
			),
			want: 1,
		},
		{
			name: "mirror repeated after a repeated record dedupes",
			rows: testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
				codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
				codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112),
				codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
				codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112),
			),
			want: 1,
		},
		{
			name: "count-only response with equal counters after a repeated record counts",
			rows: testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON("assistant", "first", testkit.TimeEarlyS5),
				codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
				codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112),
				codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
				testjsonl.CodexMsgJSON("assistant", "second", testkit.TimeLate),
				codexUsageCountLineWithCumulative(t, testkit.TimeLate, 2, 100, 40, 12, 5, 112),
			),
			want: 2,
		},
		{
			name: "equal counters from distinct responses count twice",
			rows: testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON("assistant", "first", testkit.TimeEarlyS5),
				codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
				testjsonl.CodexMsgJSON("assistant", "second", testkit.TimeLate),
				codexUsageRecordLine(t, testkit.TimeLate, "response-2", 100, 40, 12, 5, 112),
			),
			want: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, messages := runCodexParserTest(t, "usage-record.jsonl", codexUsageFixture(t, tc.rows), false)
			var got int
			for _, message := range messages {
				if len(message.TokenUsage) > 0 {
					got++
					assert.JSONEq(t, usage, string(message.TokenUsage))
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCodexTokenCountRepeatAfterDistinctRecordKeepsRecordMirror(t *testing.T) {
	t.Parallel()
	content := codexUsageFixture(t,
		testjsonl.CodexMsgJSON("assistant", "first", testkit.TimeEarlyS5),
		codexUsageCountLine(t, testkit.TimeLate, 80, 30, 10, 4, 90),
		testjsonl.CodexMsgJSON("assistant", "second", testkit.TimeLate),
		codexUsageRecordLine(t, testkit.TimeLate, "response-2", 100, 40, 12, 5, 112),
		codexUsageCountLine(t, testkit.TimeLate, 80, 30, 10, 4, 90),
		codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112),
	)
	_, messages := runCodexParserTest(t, "usage-repeat-distinct.jsonl", content, false)
	var usages []string
	for _, message := range messages {
		if len(message.TokenUsage) > 0 {
			usages = append(usages, string(message.TokenUsage))
		}
	}
	require.Len(t, usages, 2)
	assert.JSONEq(t, `{"input_tokens":50,"output_tokens":10,"cache_read_input_tokens":30,"reasoning_tokens":4}`, usages[0])
	assert.JSONEq(t, `{"input_tokens":60,"output_tokens":12,"cache_read_input_tokens":40,"reasoning_tokens":5}`, usages[1])
}

func TestCodexPendingMirrorExpiresAtTurnAcrossCheckpoint(t *testing.T) {
	t.Parallel()
	prefix := codexUsageFixture(t,
		testjsonl.CodexMsgJSON("assistant", "first", testkit.TimeEarlyS5),
		codexUsageRecordLine(t, testkit.TimeLate, "", 100, 40, 12, 5, 112),
	)
	tail := testjsonl.JoinJSONL(
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeLateS5),
		testjsonl.CodexMsgJSON("assistant", "second", testkit.TimeLateS5),
		codexUsageCountLineWithCumulative(t, testkit.TimeLateS5, 2, 100, 40, 12, 5, 112),
	) + "\n"

	fullPath := testkit.CreateFile(t, "usage-turn-full.jsonl", prefix+tail)
	_, fullMessages, err := parseCodexTestSession(t, fullPath, "local", false)
	require.NoError(t, err)
	var fullUsage int
	for _, message := range fullMessages {
		if len(message.TokenUsage) > 0 {
			fullUsage++
		}
	}
	require.Equal(t, 2, fullUsage, "a later turn's count-only usage is not the earlier record's mirror")

	incrementalPath := testkit.CreateFile(t, "usage-turn-incremental.jsonl", prefix)
	provider := newCodexTestProvider(t)
	_, prefixMessages, err := provider.parseSession(incrementalPath, "local", false)
	require.NoError(t, err)
	prefixInfo, err := os.Stat(incrementalPath)
	require.NoError(t, err)
	file, err := os.OpenFile(incrementalPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = file.WriteString(tail)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	incremental, err := provider.parseSessionFromDetailed(t.Context(), incrementalPath, prefixInfo.Size(), len(prefixMessages), false)
	require.NoError(t, err)
	require.NotNil(t, incremental)
	got := append(append([]parser.ParsedMessage(nil), prefixMessages...), incremental.messages...)
	var incrementalUsage int
	for _, message := range got {
		if len(message.TokenUsage) > 0 {
			incrementalUsage++
		}
	}
	assert.Equal(t, fullUsage, incrementalUsage)
}

// assertCodexUsageCount checks that a full parse of prefix+tail and a parse
// that resumes after prefix both attach want usages.
func assertCodexUsageCount(t *testing.T, prefix, tail string, want int) {
	t.Helper()
	countUsage := func(messages []parser.ParsedMessage) int {
		var got int
		for _, message := range messages {
			if len(message.TokenUsage) > 0 {
				got++
			}
		}
		return got
	}

	fullPath := testkit.CreateFile(t, "usage-cumulative-full.jsonl", prefix+tail)
	_, fullMessages, err := parseCodexTestSession(t, fullPath, "local", false)
	require.NoError(t, err)
	assert.Equal(t, want, countUsage(fullMessages), "full parse")

	incrementalPath := testkit.CreateFile(t, "usage-cumulative-incremental.jsonl", prefix)
	provider := newCodexTestProvider(t)
	_, prefixMessages, err := provider.parseSession(incrementalPath, "local", false)
	require.NoError(t, err)
	prefixInfo, err := os.Stat(incrementalPath)
	require.NoError(t, err)
	file, err := os.OpenFile(incrementalPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = file.WriteString(tail)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	incremental, err := provider.parseSessionFromDetailed(t.Context(), incrementalPath, prefixInfo.Size(), len(prefixMessages), false)
	require.NoError(t, err)
	require.NotNil(t, incremental)
	got := append(append([]parser.ParsedMessage(nil), prefixMessages...), incremental.messages...)
	assert.Equal(t, want, countUsage(got), "resumed parse")
}

func TestCodexRecordMirrorUsesCumulativeTotal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		calls int
		want  int
	}{
		{name: "cumulative grows by the record is its mirror", calls: 2, want: 2},
		{name: "cumulative grows past the record is a separate response", calls: 3, want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := codexUsageFixture(t,
				testjsonl.CodexMsgJSON("assistant", "first", testkit.TimeEarlyS5),
				codexUsageCountLineWithCumulative(t, testkit.TimeLate, 1, 100, 40, 12, 5, 112),
				testjsonl.CodexMsgJSON("assistant", "second", testkit.TimeLate),
				codexUsageRecordLine(t, testkit.TimeLate, "", 100, 40, 12, 5, 112),
			)
			tail := testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON("assistant", "third", testkit.TimeLate),
				codexUsageCountLineWithCumulative(t, testkit.TimeLate, tc.calls, 100, 40, 12, 5, 112),
			) + "\n"
			assertCodexUsageCount(t, prefix, tail, tc.want)
		})
	}
}

// A record's thread total identifies its mirror without an earlier
// token_count, including when the thread total carries usage from history
// this file does not contain, as in a fork or a revert page.
func TestCodexRecordMirrorUsesRecordThreadTotal(t *testing.T) {
	for _, tc := range []struct {
		name        string
		threadTotal int
		calls       int
		want        int
	}{
		{name: "first record mirror counts once", threadTotal: 112, calls: 1, want: 1},
		{name: "first record then separate response counts twice", threadTotal: 112, calls: 2, want: 2},
		{name: "inherited total mirror counts once", threadTotal: 672, calls: 6, want: 1},
		{name: "inherited total then separate response counts twice", threadTotal: 672, calls: 7, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := codexUsageFixture(t,
				testjsonl.CodexMsgJSON("assistant", "first", testkit.TimeEarlyS5),
				codexUsageRecordLineWithThreadTotal(t, testkit.TimeLate, "response-1", tc.threadTotal, 100, 40, 12, 5, 112),
			)
			tail := testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON("assistant", "second", testkit.TimeLate),
				codexUsageCountLineWithCumulative(t, testkit.TimeLate, tc.calls, 100, 40, 12, 5, 112),
			) + "\n"
			assertCodexUsageCount(t, prefix, tail, tc.want)
		})
	}
}

func TestCodexMirrorAfterTwoRecordsCountsEachOnce(t *testing.T) {
	t.Parallel()
	content := codexUsageFixture(t,
		testjsonl.CodexMsgJSON("assistant", "first", testkit.TimeEarlyS5),
		codexUsageCountLineWithCumulative(t, testkit.TimeLate, 1, 100, 40, 12, 5, 112),
		testjsonl.CodexMsgJSON("assistant", "second", testkit.TimeLate),
		codexUsageRecordLine(t, testkit.TimeLate, "response-2", 100, 40, 12, 5, 112),
		testjsonl.CodexMsgJSON("assistant", "third", testkit.TimeLate),
		codexUsageRecordLine(t, testkit.TimeLate, "response-3", 100, 40, 12, 5, 112),
		codexUsageCountLineWithCumulative(t, testkit.TimeLate, 3, 100, 40, 12, 5, 112),
	)
	_, messages := runCodexParserTest(t, "usage-two-records.jsonl", content, false)
	var got int
	for _, message := range messages {
		if len(message.TokenUsage) > 0 {
			got++
		}
	}
	assert.Equal(t, 3, got)
}

func TestCodexIdlessRecordAfterDistinctUsageCounts(t *testing.T) {
	t.Parallel()
	content := codexUsageFixture(t,
		testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
		codexUsageRecordLine(t, testkit.TimeLate, "", 100, 40, 12, 5, 112),
		codexUsageCountLine(t, testkit.TimeLate, 110, 40, 14, 6, 124),
		codexUsageRecordLine(t, testkit.TimeLate, "", 100, 40, 12, 5, 112),
	)
	_, messages := runCodexParserTest(t, "usage-idless-distinct.jsonl", content, false)
	var got int
	for _, message := range messages {
		if len(message.TokenUsage) > 0 {
			got++
		}
	}
	assert.Equal(t, 3, got)
}

func TestCodexTokenCountRepeatAfterRecordMirrorStillDedupes(t *testing.T) {
	t.Parallel()
	content := codexUsageFixture(t,
		testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
		codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
		codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112),
		codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112),
	)
	_, messages := runCodexParserTest(t, "usage-repeat.jsonl", content, false)
	require.Len(t, messages, 2)
	assert.JSONEq(t, `{"input_tokens":60,"output_tokens":12,"cache_read_input_tokens":40,"reasoning_tokens":5}`,
		string(messages[1].TokenUsage))
}

func TestCodexTokenCountDifferentFromRecordStillApplies(t *testing.T) {
	t.Parallel()
	content := codexUsageFixture(t,
		testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
		codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
		codexUsageCountLine(t, testkit.TimeLate, 110, 40, 14, 6, 124),
	)
	_, messages := runCodexParserTest(t, "usage-different.jsonl", content, false)
	require.Len(t, messages, 3)
	assert.JSONEq(t, `{"input_tokens":60,"output_tokens":12,"cache_read_input_tokens":40,"reasoning_tokens":5}`,
		string(messages[1].TokenUsage))
	assert.JSONEq(t, `{"input_tokens":70,"output_tokens":14,"cache_read_input_tokens":40,"reasoning_tokens":6}`,
		string(messages[2].TokenUsage))
}

func TestCodexRecordMirrorIncrementalMatchesFullParse(t *testing.T) {
	t.Parallel()
	prefix := codexUsageFixture(t,
		testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
		codexUsageRecordLine(t, testkit.TimeLate, "response-1", 100, 40, 12, 5, 112),
	)
	tail := codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112) + "\n"

	fullPath := testkit.CreateFile(t, "usage-full.jsonl", prefix+tail)
	full, fullMessages, err := parseCodexTestSession(t, fullPath, "local", false)
	require.NoError(t, err)
	require.NotNil(t, full)

	incrementalPath := testkit.CreateFile(t, "usage-incremental.jsonl", prefix)
	provider := newCodexTestProvider(t)
	_, prefixMessages, err := provider.parseSession(incrementalPath, "local", false)
	require.NoError(t, err)
	prefixInfo, err := os.Stat(incrementalPath)
	require.NoError(t, err)
	file, err := os.OpenFile(incrementalPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = file.WriteString(tail)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	incremental, err := provider.parseSessionFromDetailed(t.Context(), incrementalPath, prefixInfo.Size(), len(prefixMessages), false)
	require.NoError(t, err)
	require.NotNil(t, incremental)
	require.Empty(t, incremental.messages, "the mirrored token_count must not create a second message")
	assert.Equal(t, fullMessages, prefixMessages)
}

func TestCodexRecordRepeatAfterMirrorIncrementalDedupesWithoutResponseID(t *testing.T) {
	t.Parallel()
	prefix := codexUsageFixture(t,
		testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeEarlyS5),
		codexUsageRecordLine(t, testkit.TimeLate, "", 100, 40, 12, 5, 112),
		codexUsageCountLine(t, testkit.TimeLate, 100, 40, 12, 5, 112),
	)
	tail := codexUsageRecordLine(t, testkit.TimeLate, "", 100, 40, 12, 5, 112) + "\n"

	fullPath := testkit.CreateFile(t, "usage-idless-repeat-full.jsonl", prefix+tail)
	full, fullMessages, err := parseCodexTestSession(t, fullPath, "local", false)
	require.NoError(t, err)
	require.NotNil(t, full)

	incrementalPath := testkit.CreateFile(t, "usage-idless-repeat-incremental.jsonl", prefix)
	provider := newCodexTestProvider(t)
	_, prefixMessages, err := provider.parseSession(incrementalPath, "local", false)
	require.NoError(t, err)
	prefixInfo, err := os.Stat(incrementalPath)
	require.NoError(t, err)
	file, err := os.OpenFile(incrementalPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = file.WriteString(tail)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	incremental, err := provider.parseSessionFromDetailed(t.Context(), incrementalPath, prefixInfo.Size(), len(prefixMessages), false)
	require.NoError(t, err)
	require.NotNil(t, incremental)
	require.Empty(t, incremental.messages)
	assert.Equal(t, fullMessages, prefixMessages)
}

func TestCodexCursorCheckpointPersistsRecordMirrorState(t *testing.T) {
	t.Parallel()
	seed := parser.CodexCursorState{
		LastTokenUsageDigest:         parser.TokenUsageDigest(`{"input_tokens":100,"cached_input_tokens":40,"output_tokens":12,"reasoning_output_tokens":5,"total_tokens":112}`),
		LastTokenUsageRecordDigest:   parser.TokenUsageDigest(`{"input_tokens":100,"cached_input_tokens":40,"output_tokens":12,"reasoning_output_tokens":5,"total_tokens":112}`),
		PendingUsageRecordDigest:     parser.TokenUsageDigest(`{"input_tokens":100,"cached_input_tokens":40,"output_tokens":12,"reasoning_output_tokens":5,"total_tokens":112}`),
		LastTokenUsageSeen:           true,
		PendingUsageRecord:           true,
		PendingUsageRecordResponseID: "response-1",
		LastTokenUsageResponseID:     "response-1",
		LastTokenCountSeen:           true,
		LastTokenCountTotalKnown:     true,
		LastTokenCountTotal:          224,
		RecordTotalSinceTokenCount:   112,
		PendingUsageRecordTotal:      112,

		PendingUsageRecordThreadTotal:      336,
		PendingUsageRecordThreadTotalKnown: true,
	}
	blob, err := seed.MarshalBinary()
	require.NoError(t, err)
	var got parser.CodexCursorState
	require.NoError(t, got.UnmarshalBinary(blob))
	assert.Equal(t, seed.LastTokenUsageDigest, got.LastTokenUsageDigest)
	assert.Equal(t, seed.LastTokenUsageRecordDigest, got.LastTokenUsageRecordDigest)
	assert.Equal(t, seed.LastTokenUsageSeen, got.LastTokenUsageSeen)
	assert.Equal(t, seed.LastTokenUsageResponseID, got.LastTokenUsageResponseID)
	assert.Equal(t, seed.PendingUsageRecord, got.PendingUsageRecord)
	assert.Equal(t, seed.PendingUsageRecordDigest, got.PendingUsageRecordDigest)
	assert.Equal(t, seed.LastTokenCountSeen, got.LastTokenCountSeen)
	assert.Equal(t, seed.LastTokenCountTotalKnown, got.LastTokenCountTotalKnown)
	assert.Equal(t, seed.LastTokenCountTotal, got.LastTokenCountTotal)
	assert.Equal(t, seed.RecordTotalSinceTokenCount, got.RecordTotalSinceTokenCount)
	assert.Equal(t, seed.PendingUsageRecordTotal, got.PendingUsageRecordTotal)
	assert.Equal(t, seed.PendingUsageRecordThreadTotal, got.PendingUsageRecordThreadTotal)
	assert.Equal(t, seed.PendingUsageRecordThreadTotalKnown, got.PendingUsageRecordThreadTotalKnown)
	assert.Equal(t, seed.PendingUsageRecordResponseID, got.PendingUsageRecordResponseID)

	// Older checkpoints lack PendingUsageRecordTotal. Rejecting them sends the
	// caller to a full parse, as for any other version mismatch.
	for _, oldVersion := range []byte{6, 9} {
		blob[0] = oldVersion
		require.Error(t, got.UnmarshalBinary(blob))
	}
}

func codexUsageCountLineWithTotals(t *testing.T, ts string, totalInput, totalCached, totalOutput, totalReasoning, totalTokens, lastInput, lastCached, lastOutput, lastReasoning, lastTokens int) string {
	t.Helper()
	return mustCodexLine(t, map[string]any{
		"type": "event_msg", "timestamp": ts,
		"payload": map[string]any{
			"type": "token_count",
			"info": map[string]any{
				"total_token_usage": map[string]int{
					"input_tokens": totalInput, "cached_input_tokens": totalCached,
					"cache_write_input_tokens": 0, "output_tokens": totalOutput,
					"reasoning_output_tokens": totalReasoning, "total_tokens": totalTokens,
				},
				"last_token_usage": map[string]int{
					"input_tokens": lastInput, "cached_input_tokens": lastCached,
					"cache_write_input_tokens": 0, "output_tokens": lastOutput,
					"reasoning_output_tokens": lastReasoning, "total_tokens": lastTokens,
				},
				"last_usage_includes_reasoning": true,
				"model_context_window":          272000,
			},
		},
	})
}

func codexCompactedResponseLine(t *testing.T, ts, message, responseID string, window int) string {
	t.Helper()
	return mustCodexLine(t, map[string]any{
		"type": "compacted", "timestamp": ts,
		"payload": map[string]any{
			"message":                message,
			"replacement_history":    []any{},
			"compaction_response_id": responseID,
			"window_number":          window,
		},
	})
}

// TestCodexRecordMirrorAfterCompactionCountsEachResponseOnce reproduces the
// post-compaction double-counting regression where a foreground remote
// compaction records a token_usage_record (advancing thread_token_usage)
// without advancing token_count.total_token_usage. Every later response's
// mirrored token_count still trails thread_token_usage by the compaction's
// tokens and must still be recognized as a mirror.
func TestCodexRecordMirrorAfterCompactionCountsEachResponseOnce(t *testing.T) {
	t.Run("compaction with zero-counter recompute token_count", func(t *testing.T) {
		content := codexUsageFixture(t,
			testjsonl.CodexMsgJSON("assistant", "Hello.", "2026-12-01T15:00:03Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:04Z", "resp-1", 1100, 1000, 400, 100, 0, 1100),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:05Z", 1000, 400, 100, 0, 1100, 1000, 400, 100, 0, 1100),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:06Z", "resp-2", 3400, 2000, 0, 300, 0, 2300),
			codexCompactedResponseLine(t, "2026-12-01T15:00:07Z", "Summary of the earlier conversation.", "resp-2", 2),
			testjsonl.CodexTurnContextJSON("gpt-5.4", "2026-12-01T15:00:08Z"),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:09Z", 1000, 400, 100, 0, 1100, 0, 0, 0, 0, 500),
			testjsonl.CodexMsgJSON("assistant", "Hello again.", "2026-12-01T15:00:10Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:11Z", "resp-3", 4050, 600, 500, 50, 0, 650),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:12Z", 1600, 900, 150, 0, 1750, 600, 500, 50, 0, 650),
			testjsonl.CodexMsgJSON("assistant", "Third reply.", "2026-12-01T15:00:13Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:14Z", "resp-4", 4950, 800, 600, 100, 0, 900),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:15Z", 2400, 1500, 250, 0, 2650, 800, 600, 100, 0, 900),
		)
		_, messages := runCodexParserTest(t, "post-compaction.jsonl", content, false)

		// Expect: user, "Hello." (100), compaction usage-only (300),
		// compact_boundary (no usage), "Hello again." (50), "Third reply." (100).
		// No extra empty assistant rows for mirrored token_counts.
		require.Len(t, messages, 6)
		assert.Equal(t, "hello", messages[0].Content)
		assert.Equal(t, "Hello.", messages[1].Content)
		assert.Equal(t, 100, messages[1].OutputTokens)
		assert.True(t, messages[2].IsSystem)
		assert.Empty(t, messages[2].Content)
		assert.Equal(t, 300, messages[2].OutputTokens)
		assert.True(t, messages[3].IsCompactBoundary)
		assert.Empty(t, messages[3].TokenUsage)
		assert.Equal(t, "Hello again.", messages[4].Content)
		assert.Equal(t, 50, messages[4].OutputTokens)
		assert.Equal(t, "Third reply.", messages[5].Content)
		assert.Equal(t, 100, messages[5].OutputTokens)

		var totalOutput int
		for _, m := range messages {
			totalOutput += m.OutputTokens
		}
		assert.Equal(t, 550, totalOutput)
	})

	t.Run("compaction without recompute token_count", func(t *testing.T) {
		content := codexUsageFixture(t,
			testjsonl.CodexMsgJSON("assistant", "Hello.", "2026-12-01T15:00:03Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:04Z", "resp-1", 1100, 1000, 400, 100, 0, 1100),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:05Z", 1000, 400, 100, 0, 1100, 1000, 400, 100, 0, 1100),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:06Z", "resp-2", 3400, 2000, 0, 300, 0, 2300),
			codexCompactedResponseLine(t, "2026-12-01T15:00:07Z", "Summary.", "resp-2", 2),
			testjsonl.CodexTurnContextJSON("gpt-5.4", "2026-12-01T15:00:08Z"),
			testjsonl.CodexMsgJSON("assistant", "Hello again.", "2026-12-01T15:00:10Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:11Z", "resp-3", 4050, 600, 500, 50, 0, 650),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:12Z", 1600, 900, 150, 0, 1750, 600, 500, 50, 0, 650),
		)
		_, messages := runCodexParserTest(t, "post-compaction-no-recompute.jsonl", content, false)
		require.Len(t, messages, 5)
		var totalOutput int
		for _, m := range messages {
			totalOutput += m.OutputTokens
		}
		assert.Equal(t, 450, totalOutput)
	})

	t.Run("multiple compactions keep mirroring subsequent responses", func(t *testing.T) {
		content := codexUsageFixture(t,
			testjsonl.CodexMsgJSON("assistant", "First.", "2026-12-01T15:00:03Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:04Z", "resp-1", 1100, 1000, 400, 100, 0, 1100),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:05Z", 1000, 400, 100, 0, 1100, 1000, 400, 100, 0, 1100),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:06Z", "resp-2", 3400, 2000, 0, 300, 0, 2300),
			codexCompactedResponseLine(t, "2026-12-01T15:00:07Z", "Summary 1.", "resp-2", 2),
			testjsonl.CodexTurnContextJSON("gpt-5.4", "2026-12-01T15:00:08Z"),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:09Z", 1000, 400, 100, 0, 1100, 0, 0, 0, 0, 500),
			testjsonl.CodexMsgJSON("assistant", "Second.", "2026-12-01T15:00:10Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:11Z", "resp-3", 4050, 600, 500, 50, 0, 650),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:12Z", 1600, 900, 150, 0, 1750, 600, 500, 50, 0, 650),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:13Z", "resp-4", 7250, 3000, 0, 200, 0, 3200),
			codexCompactedResponseLine(t, "2026-12-01T15:00:14Z", "Summary 2.", "resp-4", 3),
			testjsonl.CodexTurnContextJSON("gpt-5.4", "2026-12-01T15:00:15Z"),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:16Z", 1600, 900, 150, 0, 1750, 0, 0, 0, 0, 400),
			testjsonl.CodexMsgJSON("assistant", "Third.", "2026-12-01T15:00:17Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:18Z", "resp-5", 7925, 600, 400, 75, 0, 675),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:19Z", 2200, 1300, 225, 0, 2425, 600, 400, 75, 0, 675),
		)
		_, messages := runCodexParserTest(t, "post-two-compactions.jsonl", content, false)
		var usageRows, totalOutput int
		for _, m := range messages {
			if len(m.TokenUsage) > 0 {
				usageRows++
			}
			totalOutput += m.OutputTokens
		}
		assert.Equal(t, 5, usageRows)
		assert.Equal(t, 725, totalOutput)
	})

	t.Run("separate identical count-only response after compaction still counts", func(t *testing.T) {
		content := codexUsageFixture(t,
			testjsonl.CodexMsgJSON("assistant", "Hello.", "2026-12-01T15:00:03Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:04Z", "resp-1", 1100, 1000, 400, 100, 0, 1100),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:05Z", 1000, 400, 100, 0, 1100, 1000, 400, 100, 0, 1100),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:06Z", "resp-2", 3400, 2000, 0, 300, 0, 2300),
			codexCompactedResponseLine(t, "2026-12-01T15:00:07Z", "Summary.", "resp-2", 2),
			testjsonl.CodexTurnContextJSON("gpt-5.4", "2026-12-01T15:00:08Z"),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:09Z", 1000, 400, 100, 0, 1100, 0, 0, 0, 0, 500),
			testjsonl.CodexMsgJSON("assistant", "First after compaction.", "2026-12-01T15:00:10Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:11Z", "resp-3", 4050, 600, 500, 50, 0, 650),
			testjsonl.CodexMsgJSON("assistant", "Second with equal counters.", "2026-12-01T15:00:12Z"),
			// Cumulative grew by 1300 (two 650-token responses), not 650.
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:13Z", 2200, 1400, 200, 0, 2400, 600, 500, 50, 0, 650),
		)
		_, messages := runCodexParserTest(t, "post-compaction-separate.jsonl", content, false)
		var usageRows, totalOutput int
		for _, m := range messages {
			if len(m.TokenUsage) > 0 {
				usageRows++
			}
			totalOutput += m.OutputTokens
		}
		assert.Equal(t, 4, usageRows)
		assert.Equal(t, 500, totalOutput)
	})

	t.Run("separate identical count-only response after compaction without recompute still counts", func(t *testing.T) {
		// When recompute_token_usage does not emit a zero-counter token_count,
		// the compacted line must still exclude the unmirrored compaction
		// record's tokens from RecordTotalSinceTokenCount so a later separate
		// response with equal per-call counters is not misclassified as a mirror.
		prefix := codexUsageFixture(t,
			testjsonl.CodexMsgJSON("assistant", "Hello.", "2026-12-01T15:00:03Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:04Z", "resp-1", 1100, 1000, 400, 100, 0, 1100),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:05Z", 1000, 400, 100, 0, 1100, 1000, 400, 100, 0, 1100),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:06Z", "resp-2", 3400, 2000, 0, 300, 0, 2300),
		)
		tail := testjsonl.JoinJSONL(
			codexCompactedResponseLine(t, "2026-12-01T15:00:07Z", "Summary.", "resp-2", 2),
			testjsonl.CodexTurnContextJSON("gpt-5.4", "2026-12-01T15:00:08Z"),
			testjsonl.CodexMsgJSON("assistant", "First after compaction.", "2026-12-01T15:00:10Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:11Z", "resp-3", 4050, 600, 500, 50, 0, 650),
			testjsonl.CodexMsgJSON("assistant", "Second with equal counters.", "2026-12-01T15:00:12Z"),
			// Cumulative grew by 1300 (two 650-token responses), not 650.
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:13Z", 2200, 1400, 200, 0, 2400, 600, 500, 50, 0, 650),
		) + "\n"
		assertCodexUsageCount(t, prefix, tail, 4)
	})

	t.Run("copied fork after parent compaction seeds cumulative baseline for first child turn", func(t *testing.T) {
		const (
			parentID = "0198c0de-0000-7000-8000-00000000c0e1"
			childID  = "0198c0de-0000-7000-8000-00000000c0e2"
		)
		parentTurn := mustCodexLine(t, map[string]any{
			"type": "turn_context", "timestamp": "2026-12-01T15:00:01Z",
			"payload": map[string]any{"turn_id": "parent-turn-1", "cwd": "/workspace/project", "model": "gpt-5.4"},
		})
		childTurn := mustCodexLine(t, map[string]any{
			"type": "turn_context", "timestamp": "2026-12-01T15:00:08Z",
			"payload": map[string]any{"turn_id": "child-turn-1", "cwd": "/workspace/project", "model": "gpt-5.4"},
		})
		parentLines := []string{
			testjsonl.CodexSessionMetaJSON(parentID, "/workspace/project", "codex_cli_rs", "2026-12-01T15:00:00Z"),
			parentTurn,
			testjsonl.CodexMsgJSON("user", "Parent prompt.", "2026-12-01T15:00:02Z"),
			testjsonl.CodexMsgJSON("assistant", "Parent reply.", "2026-12-01T15:00:03Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:04Z", "resp-1", 1100, 1000, 400, 100, 0, 1100),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:05Z", 1000, 400, 100, 0, 1100, 1000, 400, 100, 0, 1100),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:06Z", "resp-2", 3400, 2000, 0, 300, 0, 2300),
			codexCompactedResponseLine(t, "2026-12-01T15:00:07Z", "Parent summary.", "resp-2", 2),
		}

		for _, tc := range []struct {
			name            string
			extraParentLine []string
			childLines      []string
			wantUsage       int
			wantOutput      int
		}{
			{
				name: "first child response mirrored counts once",
				childLines: []string{
					childTurn,
					testjsonl.CodexMsgJSON("user", "Child prompt.", "2026-12-01T15:00:09Z"),
					testjsonl.CodexMsgJSON("assistant", "Child reply.", "2026-12-01T15:00:10Z"),
					codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:11Z", "resp-3", 4050, 600, 500, 50, 0, 650),
					codexUsageCountLineWithTotals(t, "2026-12-01T15:00:12Z", 1600, 900, 150, 0, 1750, 600, 500, 50, 0, 650),
				},
				wantUsage:  1,
				wantOutput: 50,
			},
			{
				name: "first child unmirrored record plus separate identical count-only response counts twice",
				childLines: []string{
					childTurn,
					testjsonl.CodexMsgJSON("user", "Child prompt.", "2026-12-01T15:00:09Z"),
					testjsonl.CodexMsgJSON("assistant", "Child reply 1.", "2026-12-01T15:00:10Z"),
					codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:11Z", "resp-3", 4050, 600, 500, 50, 0, 650),
					testjsonl.CodexMsgJSON("assistant", "Child reply 2.", "2026-12-01T15:00:12Z"),
					// Cumulative grew by 1300 from parent's 1100 (two 650-token responses),
					// still below thread_token_usage 4050 because of the parent compaction.
					codexUsageCountLineWithTotals(t, "2026-12-01T15:00:13Z", 2200, 1400, 200, 0, 2400, 600, 500, 50, 0, 650),
				},
				wantUsage:  2,
				wantOutput: 100,
			},
			{
				name: "repeated parent compaction record does not inflate child mirror limit",
				extraParentLine: []string{
					// Repeat resp-2 before child starts; dedup keeps RecordTotalSinceTokenCount at 0.
					codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:07Z", "resp-2", 3400, 2000, 0, 300, 0, 2300),
				},
				childLines: []string{
					childTurn,
					testjsonl.CodexMsgJSON("user", "Child prompt.", "2026-12-01T15:00:09Z"),
					testjsonl.CodexMsgJSON("assistant", "Child reply 1.", "2026-12-01T15:00:10Z"),
					codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:11Z", "resp-3", 4050, 600, 500, 50, 0, 650),
					testjsonl.CodexMsgJSON("assistant", "Child reply 2.", "2026-12-01T15:00:12Z"),
					codexUsageCountLineWithTotals(t, "2026-12-01T15:00:13Z", 2200, 1400, 200, 0, 2400, 600, 500, 50, 0, 650),
				},
				wantUsage:  2,
				wantOutput: 100,
			},
			{
				name: "unchanged parent token_count repeat preserves unmatched parent record budget",
				extraParentLine: []string{
					// Unmirrored parent SpendingOnly record (+500) followed by an
					// unchanged repeat of the earlier token_count (1100).
					codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:07Z", "resp-2b", 3900, 450, 0, 50, 0, 500),
					codexUsageCountLineWithTotals(t, "2026-12-01T15:00:07Z", 1000, 400, 100, 0, 1100, 1000, 400, 100, 0, 1100),
				},
				childLines: []string{
					childTurn,
					testjsonl.CodexMsgJSON("user", "Child prompt.", "2026-12-01T15:00:09Z"),
					testjsonl.CodexMsgJSON("assistant", "Child reply.", "2026-12-01T15:00:10Z"),
					codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:11Z", "resp-3", 4550, 600, 500, 50, 0, 650),
					// Cumulative includes parent's 1100 + parent's 500 + child's 650 = 2250.
					codexUsageCountLineWithTotals(t, "2026-12-01T15:00:12Z", 2050, 900, 200, 0, 2250, 600, 500, 50, 0, 650),
				},
				wantUsage:  1,
				wantOutput: 50,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				parentWithExtra := append(append([]string(nil), parentLines...), tc.extraParentLine...)
				writeCodexProviderSessionContent(t, root, parentID, testjsonl.JoinJSONL(parentWithExtra...))
				forkMeta := mustCodexLine(t, map[string]any{
					"type": "session_meta", "timestamp": "2026-12-01T15:00:08Z",
					"payload": map[string]any{
						"id": childID, "cwd": "/workspace/project", "originator": "codex_cli_rs",
						"forked_from_id": parentID,
					},
				})
				forkLines := append([]string{forkMeta}, parentWithExtra[1:]...)
				forkLines = append(forkLines, tc.childLines...)
				writeCodexProviderSessionContent(t, root, childID, testjsonl.JoinJSONL(forkLines...))

				provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
				require.True(t, ok)
				source := requireCodexProviderSource(t, provider, childID)
				ctx := parser.WithoutFilesystemProjectDiscovery(t.Context())
				outcome, err := provider.Parse(ctx, parser.ParseRequest{Source: source})
				require.NoError(t, err)
				require.Len(t, outcome.Results, 1)
				msgs := outcome.Results[0].Result.Messages
				var usageRows, totalOutput int
				for _, m := range msgs {
					if len(m.TokenUsage) > 0 {
						usageRows++
					}
					totalOutput += m.OutputTokens
				}
				assert.Equal(t, tc.wantUsage, usageRows)
				assert.Equal(t, tc.wantOutput, totalOutput)
			})
		}
	})

	t.Run("fork or revert page after parent compaction mirrors first record", func(t *testing.T) {
		// No prior token_count in this file; thread_token_usage includes an
		// earlier parent compaction (2300 tokens) that total_token_usage omits.
		prefix := codexUsageFixture(t,
			testjsonl.CodexMsgJSON("assistant", "Hello again.", "2026-12-01T15:00:10Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:11Z", "resp-3", 4050, 600, 500, 50, 0, 650),
		)
		tail := codexUsageCountLineWithTotals(t, "2026-12-01T15:00:12Z", 1600, 900, 150, 0, 1750, 600, 500, 50, 0, 650) + "\n"
		assertCodexUsageCount(t, prefix, tail, 1)
	})

	t.Run("resumed legacy session whose thread total starts behind token_count", func(t *testing.T) {
		// Earlier turn had only token_count (no token_usage_record); after a
		// Codex upgrade the first record starts thread_token_usage from 0
		// while token_count.total_token_usage continues from 10000.
		prefix := codexUsageFixture(t,
			testjsonl.CodexMsgJSON("assistant", "Legacy reply.", "2026-12-01T15:00:03Z"),
			codexUsageCountLineWithTotals(t, "2026-12-01T15:00:04Z", 9000, 0, 1000, 0, 10000, 9000, 0, 1000, 0, 10000),
			testjsonl.CodexTurnContextJSON("gpt-5.4", "2026-12-01T15:00:05Z"),
			testjsonl.CodexMsgJSON("assistant", "Upgraded reply.", "2026-12-01T15:00:06Z"),
			codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:07Z", "resp-2", 650, 600, 500, 50, 0, 650),
		)
		tail := codexUsageCountLineWithTotals(t, "2026-12-01T15:00:08Z", 9600, 500, 1050, 0, 10650, 600, 500, 50, 0, 650) + "\n"
		assertCodexUsageCount(t, prefix, tail, 2)
	})
}

func TestCodexPostCompactionIncrementalMatchesFullParse(t *testing.T) {
	const uuid = "0198c0de-0000-7000-8000-00000000c0df"
	lines := []string{
		testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project", "codex_cli_rs", "2026-12-01T15:00:00Z"),
		testjsonl.CodexTurnContextJSON("gpt-5.4", "2026-12-01T15:00:01Z"),
		testjsonl.CodexMsgJSON("user", "Say hello.", "2026-12-01T15:00:02Z"),
		testjsonl.CodexMsgJSON("assistant", "Hello.", "2026-12-01T15:00:03Z"),
		codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:04Z", "resp-1", 1100, 1000, 400, 100, 0, 1100),
		codexUsageCountLineWithTotals(t, "2026-12-01T15:00:05Z", 1000, 400, 100, 0, 1100, 1000, 400, 100, 0, 1100),
		codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:06Z", "resp-2", 3400, 2000, 0, 300, 0, 2300),
		codexCompactedResponseLine(t, "2026-12-01T15:00:07Z", "Summary.", "resp-2", 2),
		testjsonl.CodexTurnContextJSON("gpt-5.4", "2026-12-01T15:00:08Z"),
		codexUsageCountLineWithTotals(t, "2026-12-01T15:00:09Z", 1000, 400, 100, 0, 1100, 0, 0, 0, 0, 500),
		testjsonl.CodexMsgJSON("assistant", "Hello again.", "2026-12-01T15:00:10Z"),
		codexUsageRecordLineWithThreadTotal(t, "2026-12-01T15:00:11Z", "resp-3", 4050, 600, 500, 50, 0, 650),
		codexUsageCountLineWithTotals(t, "2026-12-01T15:00:12Z", 1600, 900, 150, 0, 1750, 600, 500, 50, 0, 650),
	}
	clearOrigins := func(msgs []parser.ParsedMessage) []parser.ParsedMessage {
		out := append([]parser.ParsedMessage(nil), msgs...)
		for i := range out {
			out[i].CodexOrigin = parser.CodexMessageOrigin{}
		}
		return out
	}

	fullContent := testjsonl.JoinJSONL(lines...)
	fullPath := testkit.CreateFile(t, "post-compact-full.jsonl", fullContent)
	_, fullMessages, err := parseCodexTestSession(t, fullPath, "local", false)
	require.NoError(t, err)
	require.Len(t, fullMessages, 5)
	want := clearOrigins(fullMessages)

	for _, split := range []struct {
		name  string
		index int
	}{
		{"after compaction record", 7},
		{"after recompute token_count", 10},
		{"between post-compaction record and mirror", 12},
	} {
		t.Run(split.name, func(t *testing.T) {
			prefix := testjsonl.JoinJSONL(lines[:split.index]...)
			tail := testjsonl.JoinJSONL(lines[split.index:]...)
			root := t.TempDir()
			path := writeCodexProviderSessionContent(t, root, uuid, prefix)
			provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			source := requireCodexProviderSource(t, provider, uuid)
			ctx := parser.WithoutFilesystemProjectDiscovery(t.Context())

			fp, err := provider.Fingerprint(ctx, source)
			require.NoError(t, err)
			parsed, err := provider.Parse(ctx, parser.ParseRequest{Source: source, Fingerprint: fp})
			require.NoError(t, err)
			require.Len(t, parsed.Results, 1)
			prefixRes := parsed.Results[0].Result
			require.NotEmpty(t, prefixRes.Checkpoint)

			// Drop the in-memory cursor cache so resume proves the binary
			// checkpoint carries the post-compaction mirror state.
			provider.(*codexProvider).cursorCache = newProductionCodexCursorCache()

			appendCodexProviderContent(t, path, tail)
			fp, err = provider.Fingerprint(ctx, source)
			require.NoError(t, err)
			inc, status, err := provider.ParseIncremental(ctx, parser.IncrementalRequest{
				Source:                  source,
				Fingerprint:             fp,
				SessionID:               "codex:" + uuid,
				Offset:                  int64(len(prefix)),
				StartOrdinal:            len(prefixRes.Messages),
				Seed:                    prefixRes.Checkpoint,
				StoredUsageTargetsExact: true,
			})
			require.NoError(t, err)
			require.Equal(t, parser.IncrementalApplied, status)
			require.Empty(t, inc.MessageTokenUsageUpdates)
			got := clearOrigins(append(append([]parser.ParsedMessage(nil), prefixRes.Messages...), inc.Messages...))
			assert.Equal(t, want, got)
		})
	}
}
