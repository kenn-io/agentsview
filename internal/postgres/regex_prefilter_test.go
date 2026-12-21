package postgres

import (
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/db"
)

func TestRegexPrefilter(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		clause  string
		args    []any
	}{
		{`\bdeadline`, `body ILIKE '%'||$1||'%' ESCAPE E'\\'`, []any{"deadline"}},
		{`(?i)invoice`, `body ~ $1`, []any{"[iI][nN][vV][oO][iI][cC][eE]"}},
		{`\d+`, `body IS NOT NULL`, nil},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			pb := &paramBuilder{}
			assert.Equal(t, tc.clause, pgPrefilterClause("body", db.RegexRequiredText(regexp.MustCompile(tc.pattern)), pb))
			assert.Equal(t, tc.args, pb.args)
		})
	}
	assert.Equal(t, `[aA]\.\\\[\]\^\$ 19`, pgFoldedPattern(`a.\[]^$ 19`))
	pb := &paramBuilder{}
	long := regexp.MustCompile(`(?i)` + strings.Repeat("a", 70000))
	assert.Equal(t, "body ~ $1", pgPrefilterClause("body", db.RegexRequiredText(long), pb))
	assert.Equal(t, []any{strings.Repeat("[aA]", 64)}, pb.args)
	pb = &paramBuilder{}
	pgPrefilterClause("body", []db.RegexText{{Text: strings.Repeat("a", 63) + "é", Fold: true}}, pb)
	pattern := pb.args[0].(string)
	assert.True(t, utf8.ValidString(pattern))
	assert.Equal(t, strings.Repeat("[aA]", 63), pattern)
}

func TestPGEncodableRegexText(t *testing.T) {
	for _, tc := range []struct {
		encoding  string
		cockroach bool
		want      []db.RegexText
	}{
		{"UTF8", false, []db.RegexText{{Text: "hello"}, {Text: "café"}, {Text: "你好"}}},
		{"", true, []db.RegexText{{Text: "hello"}, {Text: "café"}, {Text: "你好"}}},
		{"LATIN1", false, []db.RegexText{{Text: "hello"}, {Text: "café"}}},
		{"WIN1252", false, []db.RegexText{{Text: "hello"}}},
	} {
		t.Run(tc.encoding, func(t *testing.T) {
			literals := []db.RegexText{{Text: "hello"}, {Text: "café"}, {Text: "你好"}}
			store := &Store{serverEncoding: tc.encoding, cockroach: tc.cockroach}
			assert.Equal(t, tc.want, store.pgEncodableRegexText(literals))
		})
	}
}

func TestPGTrigramText(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"", false},
		{"!!!", false},
		{"a.b.c", false},
		{"ab_cd", false},
		{"ab", false},
		{"abc", true},
		{"a.bcd!", true},
		{"123", true},
		{"²³⁴", true},
		{"漢字語", true},
	} {
		t.Run(tc.text, func(t *testing.T) {
			assert.Equal(t, tc.want, pgTrigramText(tc.text))
		})
	}
}

func TestPGToolInputUnscopedTrigramPlan(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		scope   string
		want    bool
	}{
		{"needle", "all", true},
		{"needle", "", true},
		{"needle", "top", false},
		{"needle", "subordinate", false},
	} {
		t.Run(tc.pattern+"/"+tc.scope, func(t *testing.T) {
			f := db.ContentSearchFilter{Pattern: tc.pattern, Scope: tc.scope}
			literal := pgToolInputBranch(f, escapeLike(f.Pattern), &paramBuilder{})
			regex := pgToolInputCandidateBranch(f, []db.RegexText{{Text: tc.pattern}}, &paramBuilder{})
			assert.Equal(t, tc.want, strings.Contains(literal, "OFFSET 0"))
			assert.Equal(t, tc.want, strings.Contains(regex, "OFFSET 0"))
		})
	}
}

func TestPGToolInputScopedSessionVisibility(t *testing.T) {
	for _, filter := range []db.ContentSearchFilter{
		{IncludeChildren: true},
		{IncludeAutomated: true},
		{IncludeOneShot: true},
	} {
		assert.True(t, pgToolInputScoped(filter), "%+v", filter)
	}
}

func TestLiteralToolCandidatePrefilter(t *testing.T) {
	for _, branch := range []func(db.ContentSearchFilter, []db.RegexText, *paramBuilder) string{pgToolInputCandidateBranch, pgToolResultContentCandidateBranch, pgToolResultEventsCandidateBranch} {
		pb := &paramBuilder{}
		branch(db.ContentSearchFilter{Mode: "literal", Pattern: "needle"}, nil, pb)
		assert.Contains(t, pb.args, "needle", "literal tool candidates must filter unrelated bodies before decoding")
	}
}
