package stringutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLeadingPhraseQuotes(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]string{
		`«release notes»`:                 `"release notes"`,
		`“release notes”`:                 `"release notes"`,
		`„release notes“`:                 `"release notes"`,
		"«\u00a0release notes\u202f» v2":  `"release notes" v2`,
		`"他说“你好”"`:                        `"他说“你好”"`,
		`他说“你好”`:                          `他说“你好”`,
		`"a «b»" OR «c» OR “d”`:           `"a «b»" OR "c" OR "d"`,
		`«a» OR "b «c»"`:                  `"a" OR "b «c»"`,
		`fix "bug" «now»`:                 `fix "bug" «now»`,
		`"""release""" OR «final report»`: `"""release""" OR "final report"`,
		`Settings » Privacy`:              `Settings » Privacy`,
		`«release`:                        `«release`,
		`«a "b"»`:                         `«a "b"»`,
		`«   »`:                           `«   »`,
	} {
		assert.Equal(t, want, LeadingPhraseQuotes(query), query)
	}
}
