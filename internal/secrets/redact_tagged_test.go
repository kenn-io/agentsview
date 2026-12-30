package secrets

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRedactTagged(t *testing.T) {
	t.Parallel()
	tag := regexp.MustCompile(`</?mark>`)
	for text, want := range map[string]string{
		"see <mark>word</mark> here":                                   "see <mark>word</mark> here",
		"key AKIA7QHW<mark>N2DK</mark>R4FYPLJM end":                    "key AKIA…PLJM end",
		"x<mark>AKIA7QHWN2DKR4FYPLJM</mark>y":                          "x<mark>AKIA…PLJM</mark>y",
		"x<mark>AKIA7QHW<mark>N2DK</mark>R4FYPLJM</mark>y":             "xAKIA…PLJMy",
		"<mark>a</mark> x<mark>AKIA7QHW<mark>N2DK</mark>R4FYPLJM here": "a xAKIA…PLJM here",
	} {
		assert.Equal(t, want, RedactTagged(text, tag.FindAllStringIndex(text, -1)), text)
	}
}
