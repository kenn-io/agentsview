package stringutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLeadingPhraseQuotes(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]string{
		`«他说“你好”»`:                        `"他说“你好”"`,
		`“release notes”`:                 `"release notes"`,
		`„release notes“`:                 `"release notes"`,
		"«\u00a0release notes\u202f» v2":  `"release notes" v2`,
		`"他说“你好”"`:                        `"他说“你好”"`,
		`"a «b»" OR «c» OR “d”`:           `"a «b»" OR "c" OR "d"`,
		`«a» OR "b «c»"`:                  `"a" OR "b «c»"`,
		"«\vfoo\v»":                       `"foo"`,
		"«\ufefffoo\ufeff»":               `"foo"`,
		"“\u00a0\u00a0”":                  "“\u00a0\u00a0”",
		`fix "bug" «now»`:                 `fix "bug" «now»`,
		`"""release""" OR «final report»`: `"""release""" OR "final report"`,
		`«release`:                        `«release`,
		`«a "b"»`:                         `«a "b"»`,
		`«   »`:                           `«   »`,
	} {
		assert.Equal(t, want, LeadingPhraseQuotes(query), query)
	}
}
