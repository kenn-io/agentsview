package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompactClaudeEntry(t *testing.T) {
	tests := []struct {
		name string
		line string
		want string
	}{
		{
			name: "prompt origin retains kind without unrelated origin fields",
			line: `{"turnOrigin":"sdk","origin":{"kind":"human","body":"discard"}}`,
			want: `{"turnOrigin":"sdk","origin":{"kind":"human"}}`,
		},
		{
			name: "assistant entry keeps whitelisted fields in fixed order",
			line: `{"type":"assistant","uuid":"u1","parentUuid":"p1",` +
				`"timestamp":"2026-01-02T03:04:05Z","cwd":"/tmp/x",` +
				`"message":{"model":"m1","content":[{"type":"text","text":"hi"}],` +
				`"id":"msg1","usage":{"input_tokens":1},"stop_reason":"end_turn"}}`,
			want: `{"uuid":"u1","parentUuid":"p1",` +
				`"timestamp":"2026-01-02T03:04:05Z",` +
				`"message":{"content":[{"type":"text","text":"hi"}],` +
				`"id":"msg1","stop_reason":"end_turn","model":"m1",` +
				`"usage":{"input_tokens":1}}}`,
		},
		{
			name: "missing groups and fields are omitted",
			line: `{"uuid":"u2","sessionId":"s","gitBranch":"main"}`,
			want: `{"uuid":"u2"}`,
		},
		{
			name: "empty entry",
			line: `{}`,
			want: `{}`,
		},
		{
			name: "null values are preserved",
			line: `{"parentUuid":null,"isSidechain":false,"isMeta":true}`,
			want: `{"parentUuid":null,"isSidechain":false,"isMeta":true}`,
		},
		{
			name: "duplicate keys keep the first occurrence",
			line: `{"uuid":"first","uuid":"second",` +
				`"message":{"id":"m-first"},"message":{"id":"m-second"}}`,
			want: `{"uuid":"first","message":{"id":"m-first"}}`,
		},
		{
			name: "duplicate keys inside a group keep the first occurrence",
			line: `{"message":{"model":"a","model":"b"}}`,
			want: `{"message":{"model":"a"}}`,
		},
		{
			name: "non-object message is dropped",
			line: `{"uuid":"u3","message":"oops"}`,
			want: `{"uuid":"u3"}`,
		},
		{
			name: "snapshot and toolUseResult groups",
			line: `{"uuid":"u4","snapshot":{"timestamp":"t1","extra":1},` +
				`"toolUseResult":{"agentId":"a1",` +
				`"persistedOutputPath":"/p","stdout":"noise"}}`,
			want: `{"uuid":"u4","snapshot":{"timestamp":"t1"},` +
				`"toolUseResult":{"agentId":"a1",` +
				`"persistedOutputPath":"/p"}}`,
		},
		{
			name: "escaped key is read by gjson",
			line: `{"uu\u0069d":"u5","message":{"id":"m5","extra":1}}`,
			want: `{"uuid":"u5","message":{"id":"m5"}}`,
		},
		{
			name: "missing comma is read by gjson",
			line: `{"uuid":"u6" "parentUuid":"p6","message":{"id":"m6" "model":"x"}}`,
			want: `{"uuid":"u6","parentUuid":"p6","message":{"id":"m6","model":"x"}}`,
		},
		{
			name: "requestId and compact summary flags",
			line: `{"requestId":"req_1","isCompactSummary":true,` +
				`"isSidechain":true}`,
			want: `{"isCompactSummary":true,"isSidechain":true,` +
				`"requestId":"req_1"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, compactClaudeEntry([]byte(tt.line)))
		})
	}
}

// compactClaudeEntry reads a line with its own scanner and falls back to
// gjson for lines the scanner rejects. Where the scanner accepts a line, both
// must keep the same fields.
func assertCompactScansAgree(t *testing.T, line string) {
	t.Helper()
	strict := newClaudeCompactEntry()
	if !strict.scan([]byte(line)) {
		return
	}
	lenient := newClaudeCompactEntry()
	lenient.scanLenient([]byte(line))
	require.Equal(t, lenient.String(), strict.String(), "line %q", line)
}

var compactClaudeEntrySeeds = []string{
	`{"turnOrigin":"sdk","origin":{"kind":"human","body":"discard"}}`,
	`{"uuid":"first","uuid":"second","message":{"id":"m-first"},"message":{"id":"m-second"}}`,
	`{"uuid":"u3","message":"oops"}`,
	`{"uuid":"u4","snapshot":{"timestamp":"t1","extra":1},"toolUseResult":{"agentId":"a1","stdout":"noise"}}`,
	`{"message":{"content":[{"type":"tool_result","content":"a\"}\\"}],"usage":{"input_tokens":1}},"uuid":null}`,
	`{"uuid":"u1"}"parentUuid":"p1"`,
	`{"message":{"id":"m1"}"model":"x"}`,
	`{"message":{"id":.},"uuid":"u"}`,
	`{"uuid":,"parentUuid":"p"}`,
}

func TestCompactClaudeEntryScansAgree(t *testing.T) {
	for _, line := range compactClaudeEntrySeeds {
		assertCompactScansAgree(t, line)
	}
	for _, line := range jsonObjectSeeds {
		assertCompactScansAgree(t, line)
	}
}

func FuzzCompactClaudeEntryScan(f *testing.F) {
	for _, line := range compactClaudeEntrySeeds {
		f.Add(line)
	}
	f.Fuzz(func(t *testing.T, line string) {
		assertCompactScansAgree(t, line)
	})
}

// A builder sized too small grows by copying everything written so far, which
// for a multi-megabyte line is a second copy of it.
func TestCompactClaudeEntryAllocatesOnlyTheResult(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts are unreliable under the race detector")
	}
	for _, line := range []string{
		`{"message":{"content":"only a nested field"}}`,
		`{"uuid":"u1","parentUuid":"p1","timestamp":"t","requestId":"r",` +
			`"snapshot":{"timestamp":"t"},"message":{"content":[],"id":"m","model":"x"},` +
			`"toolUseResult":{"agentId":"a","searchCount":1},"origin":{"kind":"human"}}`,
	} {
		entry := []byte(line)
		allocs := testing.AllocsPerRun(100, func() {
			_ = compactClaudeEntry(entry)
		})
		assert.InDelta(t, 1, allocs, 0, "line %q", line)
	}
}

// compactClaudeEntry runs once per retained message during a full
// parse, so its per-call cost is a direct multiplier on archive-scale
// sync CPU. Keep it single-pass; see the benchmark before adding
// per-field gjson lookups.
func BenchmarkCompactClaudeEntry(b *testing.B) {
	line := []byte(`{"type":"assistant","uuid":"3f2a0d2e-1111-4222-8333-444455556666",` +
		`"parentUuid":"9a8b7c6d-1111-4222-8333-444455556666",` +
		`"timestamp":"2026-01-02T03:04:05.678Z","sessionId":"sess-1",` +
		`"cwd":"/Users/test/code/project","gitBranch":"feature/x",` +
		`"version":"2.1.0","requestId":"req_011CRnStkoAQ",` +
		`"message":{"model":"claude-sonnet-4-20250514","id":"msg_01ABC",` +
		`"type":"message","role":"assistant",` +
		`"content":[{"type":"text","text":"Let me look at the sync engine and ` +
		`figure out why the batch writer retries are not sharing one code path."},` +
		`{"type":"tool_use","id":"toolu_42","name":"Read",` +
		`"input":{"file_path":"internal/sync/engine.go"}}],` +
		`"stop_reason":"tool_use","usage":{"input_tokens":1200,"output_tokens":340,` +
		`"cache_creation_input_tokens":90,"cache_read_input_tokens":15000}}}`)
	b.SetBytes(int64(len(line)))
	for b.Loop() {
		_ = compactClaudeEntry(line)
	}
}
