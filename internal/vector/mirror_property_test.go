//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package vector

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"hegel.dev/go/hegel"
)

// TestDocKeySessionPrefixesMatchOnlyTheirSession pins what lets a store
// sorted by doc key narrow a session's reads to its key prefixes: every key
// DocKey builds for a session starts with exactly one of that session's
// prefixes, and with none of another session's. Components come from a
// small alphabet heavy in delimiters and escape sequences, so sessions that
// share a prefix, contain ':' or '%', or equal each other all occur.
func TestDocKeySessionPrefixesMatchOnlyTheirSession(t *testing.T) {
	t.Parallel()
	component := hegel.Map(
		hegel.Lists(hegel.SampledFrom([]string{"a", "b", ":", "#", "%", "%3A", "o", "r"})).MaxSize(3),
		func(parts []string) string { return strings.Join(parts, "") },
	)
	matches := func(key, sessionID string) int {
		n := 0
		for _, p := range DocKeySessionPrefixes(sessionID) {
			if strings.HasPrefix(key, p) {
				n++
			}
		}
		return n
	}
	hegel.Test(t, func(ht *hegel.T) {
		kind := hegel.Draw(ht, hegel.SampledFrom([]string{"user", "run"}))
		session := hegel.Draw(ht, component)
		other := hegel.Draw(ht, component)
		uuid := hegel.Draw(ht, component)
		ordinal := hegel.Draw(ht, hegel.Integers(0, 2))
		occurrence := hegel.Draw(ht, hegel.Integers(1, 3))

		key := DocKey(kind, session, uuid, ordinal, occurrence)
		assert.Equal(ht, 1, matches(key, session), "key %q of session %q", key, session)
		if other != session {
			assert.Zero(ht, matches(key, other), "key %q of session %q vs %q", key, session, other)
		}
	}, hegel.WithTestCases(2000), hegel.WithDatabase(""))
}
