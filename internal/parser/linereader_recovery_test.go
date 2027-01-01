package parser_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestRecoverTrailingJSONObjects(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		line string
		want []string
	}{
		{
			name: "cut_off_string_followed_by_complete_entry",
			line: `{"type":"assistant","text":"cut off here{"type":"user","uuid":"u2","message":{"role":"user","content":"next prompt"}}`,
			want: []string{`{"type":"user","uuid":"u2","message":{"role":"user","content":"next prompt"}}`},
		},
		{
			name: "escaped_quotes_and_braces_inside_recovered_string",
			line: `{"partial":"bad\"}{"type":"user","content":"code { return \"ok\\\\\" }"}`,
			want: []string{`{"type":"user","content":"code { return \"ok\\\\\" }"}`},
		},
		{
			name: "two_complete_objects_without_newline",
			line: `{"type":"user","content":"first"}{"type":"assistant","content":"second"}`,
			want: []string{`{"type":"user","content":"first"}`, `{"type":"assistant","content":"second"}`},
		},
		{
			name: "cut_off_followed_by_two_complete_objects",
			line: `{"cut":true,"x":"ab{"type":"user","content":"one"}{"type":"assistant","content":"two"}`,
			want: []string{`{"type":"user","content":"one"}`, `{"type":"assistant","content":"two"}`},
		},
		{
			name: "unterminated_write_without_closing_brace",
			line: `{"type":"user","content":"still writing`,
			want: nil,
		},
		{
			name: "trailing_empty_object_ignored",
			line: `{"cut":"x"{}`,
			want: nil,
		},
		{
			name: "malformed_trailing_object_rejected",
			line: `{"cut":"x"{"type":broken}`,
			want: nil,
		},
		{
			name: "truncated_outer_object_ending_at_nested_object_not_split",
			line: `{"type":"progress","uuid":"p1","data":{"type":"agent_progress","message":{"type":"assistant","uuid":"sub1","message":{"role":"assistant","content":[{"type":"text","text":"subagent"}]}}`,
			want: nil,
		},
		{
			name: "truncated_outer_array_ending_at_nested_object_not_split",
			line: `{"type":"assistant","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}`,
			want: nil,
		},
		{
			name: "truncated_outer_object_followed_by_complete_object_recovers_only_outer",
			line: `{"type":"progress","data":{"message":{"type":"assistant","uuid":"sub1"}}{"type":"user","content":"real prompt"}`,
			want: []string{`{"type":"user","content":"real prompt"}`},
		},
		{
			name: "complete_record_followed_by_truncated_progress_envelope_not_split",
			line: `{"type":"ai-title","aiTitle":"x"}{"type":"progress","data":{"message":{"type":"assistant","uuid":"sub1"}}`,
			want: nil,
		},
		{
			name: "truncated_progress_envelope_with_duplicate_keys_not_split",
			line: `{"type":"progress","type":"progress","data":{"message":{"type":"assistant","uuid":"sub1"}}`,
			want: nil,
		},
		{
			name: "consecutive_interrupted_writes_before_complete_prompt_do_not_promote_nested_subagent",
			line: `{"type":"assistant","text":"cut1{"type":"progress","data":{"message":{"type":"assistant","uuid":"sub1","message":{"role":"assistant","content":[{"type":"text","text":"subagent"}]}}}{"type":"user","uuid":"u2","message":{"role":"user","content":"real prompt"}}`,
			want: []string{`{"type":"user","uuid":"u2","message":{"role":"user","content":"real prompt"}}`},
		},
		{
			name: "truncated_outer_object_followed_by_multiple_complete_objects",
			line: `{"type":"progress","data":{"message":{"type":"assistant","uuid":"sub1"}}{"type":"user","content":"first"}{"type":"assistant","content":"second"}`,
			want: []string{`{"type":"user","content":"first"}`, `{"type":"assistant","content":"second"}`},
		},
		{
			name: "consecutive_interrupted_writes_with_truncated_array_not_split",
			line: `{"cut":"x{"type":"assistant","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}`,
			want: nil,
		},
		{
			name: "interrupted_string_ending_in_colon_recovers_next_record",
			line: `{"type":"user","text":"url: {"type":"user","content":"after colon"}`,
			want: []string{`{"type":"user","content":"after colon"}`},
		},
		{
			name: "interrupted_string_ending_in_comma_recovers_next_record",
			line: `{"type":"user","text":"one, {"type":"user","content":"after comma"}`,
			want: []string{`{"type":"user","content":"after comma"}`},
		},
		{
			name: "interrupted_string_ending_in_open_bracket_recovers_next_record",
			line: `{"type":"user","text":"items [ {"type":"user","content":"after bracket"}`,
			want: []string{`{"type":"user","content":"after bracket"}`},
		},
		{
			name: "interrupted_string_with_escaped_quote_before_colon_recovers_next_record",
			line: `{"type":"user","text":"say \"hi\": {"type":"user","content":"after escaped quote colon"}`,
			want: []string{`{"type":"user","content":"after escaped quote colon"}`},
		},
		{
			name: "consecutive_interrupted_writes_ending_in_structural_colon_do_not_leak_nested",
			line: `{"a":"broken{"type":"progress","data":{"type":"assistant","uuid":"sub1"}{"type":"user","content":"outer"}`,
			want: []string{`{"type":"user","content":"outer"}`},
		},
		{
			name: "consecutive_interrupted_writes_ending_in_structural_bracket_do_not_leak_nested",
			line: `{"a":"broken{"type":"progress","items":[{"type":"assistant","uuid":"sub1"}{"type":"user","content":"outer"}`,
			want: []string{`{"type":"user","content":"outer"}`},
		},
		{
			name: "consecutive_interrupted_writes_ending_in_structural_comma_do_not_leak_nested",
			line: `{"a":"broken{"type":"progress","items":[1,{"type":"assistant","uuid":"sub1"}{"type":"user","content":"outer"}`,
			want: []string{`{"type":"user","content":"outer"}`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := parser.RecoverTrailingJSONObjects(tc.line)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRecoverTrailingJSONObjectsManyConcatenatedRecords(t *testing.T) {
	t.Parallel()
	const count = 64
	rec := `{"type":"user","uuid":"u1","message":{"role":"user","content":"hello"}}`
	line := append([]byte(`{"cut":"bad`), bytes.Repeat([]byte(rec), count)...)

	got := parser.RecoverTrailingJSONObjectsBytes(line)
	require.Len(t, got, count)
	assert.Equal(t, rec, string(got[0]))
	assert.Equal(t, rec, string(got[count-1]))

	concatOnly := bytes.Repeat([]byte(rec), count)
	gotAll := parser.RecoverTrailingJSONObjectsBytes(concatOnly)
	require.Len(t, gotAll, count)
	assert.Equal(t, rec, string(gotAll[0]))
	assert.Equal(t, rec, string(gotAll[count-1]))
}

func TestReadJSONLFromCountingRecoversTerminatedDamagedLineOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	line1 := `{"type":"user","content":"first"}` + "\n"
	line2 := `{"type":"assistant","content":"cut{"type":"user","content":"recovered"}` + "\n"
	line3 := `{"type":"assistant","content":"partial_eof{"type":"user","content":"unterminated"}` // no trailing newline
	require.NoError(t, os.WriteFile(path, []byte(line1+line2+line3), 0o644))

	var seen []string
	consumed, skipped, err := parser.ReadJSONLFromCounting(t.Context(), path, 0, 0, func(line string) {
		seen = append(seen, line)
	})
	require.NoError(t, err)
	assert.Equal(t, 0, skipped)
	assert.Equal(t, []string{
		`{"type":"user","content":"first"}`,
		`{"type":"user","content":"recovered"}`,
	}, seen)
	// Offset advances through the terminated damaged line, NOT past the
	// unterminated partial line at EOF.
	assert.Equal(t, int64(len(line1)+len(line2)), consumed)

	// Full-file scan recovers the complete trailing record even without a final newline.
	var seenFull []string
	skippedFull, err := parser.ReadJSONLFullCounting(t.Context(), path, func(line string) {
		seenFull = append(seenFull, line)
	})
	require.NoError(t, err)
	assert.Equal(t, 0, skippedFull)
	assert.Equal(t, []string{
		`{"type":"user","content":"first"}`,
		`{"type":"user","content":"recovered"}`,
		`{"type":"user","content":"unterminated"}`,
	}, seenFull)
}
