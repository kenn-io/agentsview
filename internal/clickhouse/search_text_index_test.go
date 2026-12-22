package clickhouse

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTextLookupIndexed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lookup textLookup
		want   textLookup
		usable bool
	}{
		{"three characters", lookupAll("abc"), textLookup{[]string{"abc"}, 1}, true},
		{"too short", lookupAll("ab"), textLookup{nil, 0}, false},
		{"characters, not bytes", lookupAll("é界"), textLookup{nil, 0}, false},
		{"context-dependent lowercase", lookupAll("ΟΔΟΣ"), textLookup{nil, 0}, false},
		{"invalid UTF-8", lookupAll("abc\xff"), textLookup{nil, 0}, false},
		{"all but the short word", lookupAll("abc", "s", "def"), textLookup{[]string{"abc", "def"}, 2}, true},
		{"two of three with one short", textLookup{[]string{"abc", "s", "def"}, 2}, textLookup{[]string{"abc", "def"}, 1}, true},
		{"the short word alone could match", textLookup{[]string{"abc", "s", "def"}, 1}, textLookup{[]string{"abc", "def"}, 0}, false},
		{"long text", lookupAll(strings.Repeat("é", 70)), textLookup{[]string{strings.Repeat("é", 64)}, 1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, usable := tc.lookup.indexed()
			assert.Equal(t, tc.usable, usable)
			assert.Equal(t, tc.want, got)
		})
	}
}
