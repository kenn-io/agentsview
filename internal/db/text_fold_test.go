package db

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/search/textmatch"
	"go.kenn.io/kit/search/textmatch/textmatchtest"
)

// The search indexes hold folded text. When a kit or Unicode update changes
// this hash, bump searchCorpusVersion, substringIndexVersion,
// sessionNameIndexVersion, and recallFTSVersion so archives rebuild them.
func TestTextFoldRuleMatchesIndexVersions(t *testing.T) {
	t.Parallel()
	hash := sha256.New()
	for r := range unicode.MaxRune {
		if utf8.ValidRune(r) {
			fmt.Fprintln(hash, textmatch.Fold("a"+string(r)))
		}
	}
	assert.Equal(t, "5314e2a81477c629a17fd6b2fd584503e04ebdc9524032d037549b672452ad28",
		hex.EncodeToString(hash.Sum(nil)))
}

func TestFoldStoredMatchesTextMatchFold(t *testing.T) {
	long := strings.Repeat("Plain Words ", 8)
	texts := []string{
		"", long, "E\u0301COLE " + long, long + "Zoe\u0308", "A <\u0338 B",
		"Straße — " + long + "ＡＢＣ → ОТЧЁТ, и\u0306, ǅ, İ", "bad \xff\xfe Byte",
	}
	for _, e := range textmatchtest.Examples() {
		texts = append(texts, e.Text, long+e.Text+long+e.Query)
	}
	for _, text := range texts {
		assert.Equal(t, textmatch.Fold(text), foldStored(text), "%q", text)
	}
}

func TestRecallListFollowsTextMatchExamples(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "s1", "agentsview")
	for i, e := range textmatchtest.Examples() {
		project := fmt.Sprintf("tm-%d", i)
		_, err := d.InsertRecallEntry(t.Context(), RecallEntry{
			ID: project, Type: "fact", Scope: "project", Status: "accepted",
			Title: "t", Body: e.Text, Project: project, SourceSessionID: "s1",
		})
		require.NoError(t, err)
		entries, err := d.listRecallEntries(t.Context(), NormalizeRecallQuery(RecallQuery{Project: project, Text: e.Query}), true)
		require.NoError(t, err)
		assert.Equal(t, e.Match, len(entries) == 1, "%+q in %+q", e.Query, e.Text)
	}
}

func TestSearchSessionToolOutputFoldsCase(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedUnitSession(t, d, "demo", nil, []Message{
		{Role: "assistant", Content: "ran it", ToolCalls: []ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "t1", ResultContent: "мюллер",
		}}},
		{Ordinal: 1, Role: "assistant", Content: "ran it again", ToolCalls: []ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "t2",
			ResultEvents: []ToolResultEvent{{Content: "отчет"}},
		}}},
	})
	for query, want := range map[string][]int{"МЮЛЛЕР": {0}, "ОТЧЕТ": {1}} {
		ordinals, err := d.SearchSession(t.Context(), "demo", query)
		require.NoError(t, err)
		assert.Equal(t, want, ordinals, query)
	}
}

func TestSearchContentMatchingRules(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedUnitSession(t, d, "demo", nil, []Message{
		{Role: "user", Content: "the word мюллер, and Зайка typed apart: За" + "и\u0306ка"},
		{Ordinal: 1, Role: "assistant", Content: "ran it", ToolCalls: []ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "t1", ResultContent: "Müller",
		}}},
	})
	for _, tc := range []struct {
		name, pattern, mode, source string
		want                        int
	}{
		{"tool output ignores case only", "muller", "substring", "tool_result", 0},
		{"tool output folds case", "MÜLLER", "substring", "tool_result", 1},
		{"message folds case", "МЮЛЛЕР", "substring", "messages", 1},
		{"regex edge finds a decomposed letter", "и", "regex", "messages", 1},
		{"regex matches as typed", "muller|мюллер|Muller", "regex", "tool_result", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			page, err := d.SearchContent(t.Context(), ContentSearchFilter{
				Pattern: tc.pattern, Mode: tc.mode, Sources: []string{tc.source},
			})
			require.NoError(t, err)
			assert.Len(t, page.Matches, tc.want)
		})
	}
}
