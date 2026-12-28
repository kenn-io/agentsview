package friction

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Message.Text holds the assistant text extracted from content blocks. The
// tool-only examples pass the resulting text, rather than tool input.
func TestDetectWorkarounds(t *testing.T) {
	tests := []struct {
		name string
		msgs []Message
		want []string
	}{
		{"for_now", []Message{assistant("Using a hardcoded value for now until config is wired.")}, []string{"for now"}},
		{"one_per_message", []Message{assistant("TODO: refactor this hack workaround later.")}, []string{"workaround"}},
		{"lowest_pattern_index_not_text_position", []Message{assistant("hack temporary")}, []string{"temporary"}},
		{"hardcoded", []Message{assistant("A hardcoded value remains.")}, []string{"hardcoded"}},
		{"skip_tool_use_blocks", []Message{assistant("I ran the command.")}, []string{}},
		{"text_blocks_in_list", []Message{assistant("Quick fix incoming.")}, []string{"quick fix"}},
		{"case_insensitive", []Message{assistant("HACK: this is gross.")}, []string{"hack"}},
		{"no_match", []Message{assistant("All systems nominal. Tests passing.")}, []string{}},
		{"user_role_skipped", []Message{user("TODO this is from the user, should not match")}, []string{}},
		{"no_word_boundaries", []Message{assistant("the hackathon was temporarily moved")}, []string{"hack"}},
		{"todo_in_ordinary_prose", []Message{assistant("All data collected. Let me update the todo list and finalize")}, []string{"TODO"}},
		{"empty_text_skipped", []Message{assistant("")}, []string{}},
		{"tool_role_skipped", []Message{tool("bash", "for now")}, []string{}},
		{"unicode_case_fold", []Message{assistant("A worKaround remains.")}, []string{"workaround"}},
		{"lowercase_is_not_case_fold", []Message{assistant("A quİck fİx remains.")}, []string{}},
		{"folded_prefix_byte_width", []Message{assistant("ȺİſK: A quİck fİx and a worKaround remain.")}, []string{"workaround"}},
		{"marker_after_long_reply", []Message{assistant(strings.Repeat("All tests pass. ", 1000) + "for now")}, []string{"for now"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DetectWorkarounds(numbered(tt.msgs...), "s1")
			assert.Equal(t, tt.want, labels(got))
			for _, s := range got {
				assert.Equal(t, KindWorkaround, s.Kind)
				assert.Equal(t, SubjectSession, s.SubjectKind)
				assert.Equal(t, DetectorWorkaround, s.Detector)
				assert.Equal(t, "s1", s.SubjectID)
			}
		})
	}
}

func TestDetectWorkaroundsContext(t *testing.T) {
	tests := []struct {
		name string
		text string
	}{
		{"ascii", "FIXME " + strings.Repeat("x", 300)},
		{"multibyte_counts_runes", "FIXME " + strings.Repeat("日", 300)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DetectWorkarounds([]Message{assistant(tt.text)}, "s1")
			require.Len(t, got, 1)
			head, cut := CutByDetector(KindWorkaround, got[0].Text)
			assert.True(t, cut)
			assert.Equal(t, 200, utf8.RuneCountInString(head))
			assert.True(t, strings.HasPrefix(tt.text, head))
		})
	}
	short := DetectWorkarounds([]Message{assistant("for now")}, "s1")
	require.Len(t, short, 1)
	assert.Equal(t, "for now", short[0].Text)

	detect := func(text string) Signal {
		t.Helper()
		got := DetectWorkarounds([]Message{assistant(text)}, "s1")
		require.Len(t, got, 1)
		return got[0]
	}
	intro := strings.Repeat("a", 226) + ". "
	original := Signal{Kind: KindWorkaround, Label: "workaround", Text: intro[:200] + TruncatedMarker, SubjectID: "s1"}
	action := "Workaround: use the second printer."
	got := detect(intro + action)
	assert.Equal(t, action, got.Evidence)
	assert.Equal(t, original.Text, got.Text)
	assert.Equal(t, original.Title(), got.Title())
	assert.Equal(t, original.Fingerprint(), got.Fingerprint())
	assert.Contains(t, string(RenderMarkdown(DigestSnapshot{Signals: []Signal{got}})), action)
	const boundary = "Workaround: export as CSV."
	assert.Contains(t, detect(intro[:198-len(boundary)]+". "+boundary+" Next.").Evidence, boundary)
	const example = "Workaround: e.g. Export as CSV."
	assert.Contains(t, detect(intro+example).Evidence, example)
	const chinese = "Workaround:切换打印机。"
	assert.Equal(t, chinese+strings.Repeat("日", 200-utf8.RuneCountInString(chinese))+TruncatedMarker, detect(intro+chinese+strings.Repeat("日", 200)).Evidence)
	late := "When " + strings.Repeat("the printer stalls and ", 5) + "the workaround is to use CSV."
	assert.Equal(t, late, detect(intro+late).Evidence)
	wrapped := "Workaround:\r\nexport the table as CSV."
	assert.Equal(t, wrapped, detect(intro[:185]+". "+wrapped).Evidence)
	assert.Empty(t, detect("Workaround: use CSV.").Evidence)
	assert.Equal(t, "Workaround: use CSV.", detect(strings.Repeat("a", 187)+". Workaround: use CSV.").Evidence)
	assert.Equal(t, strings.Repeat("日", 100)+"Workaround: use CSV.", detect(strings.Repeat("日", 240)+"Workaround: use CSV.").Evidence)
	token := "sk-" + strings.Repeat("x", 110)
	got = detect(intro + token + " workaround: use CSV.")
	assert.NotContains(t, got.Evidence, strings.Repeat("x", 20))
	assert.Contains(t, got.Evidence, "use CSV")
}

func TestDetectDeferrals(t *testing.T) {
	tests := []struct {
		name string
		msgs []Message
		want []string
	}{
		{"come_back", []Message{assistant("I'll come back to this after the tests pass.")}, []string{"come back later"}},
		{"short_text", []Message{assistant("next session")}, []string{"next session"}},
		{"first_match_wins", []Message{assistant("I'll come back to this next session.")}, []string{"come back later"}},
		{"user_role_skipped", []Message{user("please punt on this until next session")}, []string{}},
		{"tool_blocks_excluded", []Message{assistant("I ran the command.")}, []string{}},
		{"no_match", []Message{assistant("All requested work is complete.")}, []string{}},
		{"defer", []Message{assistant("Let me defer that until the next pass.")}, []string{"defer"}},
		{"deferring", []Message{assistant("Deferring this until review.")}, []string{"deferring"}},
		{"punt", []Message{assistant("I'm punting on that one.")}, []string{"punt"}},
		{"leave_for_later", []Message{assistant("Leaving it for later.")}, []string{"leave for later"}},
		{"park_for_now", []Message{assistant("Parking this for now.")}, []string{"park for now"}},
		{"circle_back", []Message{assistant("We can circle back on the naming.")}, []string{"circle back"}},
		{"skipping_for_now", []Message{assistant("Skipping for now.")}, []string{"skipping for now"}},
		{"unicode_case_fold", []Message{assistant("Next ſeſſion.")}, []string{"next session"}},
		{"unicode_initial_keeps_ascii_boundary", []Message{assistant("ſkipping for now.")}, []string{}},
		{"embedded_marker_is_not_a_word", []Message{assistant("unext session")}, []string{}},
		{"unmatched_earlier_marker", []Message{assistant("Leave the notes here for the next session.")}, []string{"next session"}},
		{"folded_prefix_byte_width", []Message{assistant("ȺİſK: I'll come back to this.")}, []string{"come back later"}},
		{"long_prefix_keeps_word_boundary", []Message{assistant(strings.Repeat("x", 1000) + "next session")}, []string{}},
		{"marker_after_long_reply", []Message{assistant(strings.Repeat("All tests pass. ", 1000) + "defer this")}, []string{"defer"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DetectDeferrals(numbered(tt.msgs...), "s1")
			assert.Equal(t, tt.want, labels(got))
			for _, s := range got {
				assert.Equal(t, KindDeferral, s.Kind)
				assert.Equal(t, SubjectSession, s.SubjectKind)
				assert.Equal(t, DetectorDeferral, s.Detector)
				assert.Equal(t, "s1", s.SubjectID)
				assert.Empty(t, s.Text)
			}
		})
	}
}

func BenchmarkTextDetectors(b *testing.B) {
	msgs := []Message{assistant(strings.Repeat("The implementation is complete and all tests pass. ", 160))}
	b.ReportAllocs()
	b.SetBytes(int64(len(msgs[0].Text)))
	for b.Loop() {
		DetectWorkarounds(msgs, "s1")
		DetectDeferrals(msgs, "s1")
	}
}

// Common marker words must not send long replies through every regex. Include
// both actual findings and ordinary prose that contains a necessary keyword.
func BenchmarkTextDetectorsMarkers(b *testing.B) {
	for _, suffix := range []string{"TODO: finish the configuration.", "hack", "next session", "I will leave the details here."} {
		b.Run(suffix, func(b *testing.B) {
			msgs := []Message{assistant(strings.Repeat("The implementation is complete and all tests pass. ", 160) + suffix)}
			b.ReportAllocs()
			b.SetBytes(int64(len(msgs[0].Text)))
			for b.Loop() {
				DetectWorkarounds(msgs, "s1")
				DetectDeferrals(msgs, "s1")
			}
		})
	}
}

func TestTextDetectorsIndependentAndPreserveMessageIdentity(t *testing.T) {
	when := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	msgs := []Message{
		{Ordinal: 7, Role: "assistant", Text: "Skipping for now while we validate the migration.", Timestamp: when},
		{Ordinal: 8, Role: "assistant", Text: "FIXME before the next session.", Timestamp: when.Add(time.Minute)},
	}
	workarounds := DetectWorkarounds(msgs, "s1")
	deferrals := DetectDeferrals(msgs, "s1")
	require.Len(t, workarounds, 2)
	require.Len(t, deferrals, 2)
	assert.Equal(t, []string{"for now", "FIXME"}, labels(workarounds))
	assert.Equal(t, []string{"skipping for now", "next session"}, labels(deferrals))
	for _, signals := range [][]Signal{workarounds, deferrals} {
		for i, s := range signals {
			require.NotNil(t, s.Ordinal)
			assert.Equal(t, msgs[i].Ordinal, *s.Ordinal)
			assert.Equal(t, msgs[i].Timestamp, s.OccurredAt)
			assert.Equal(t, "s1", s.SubjectID)
		}
	}
}
