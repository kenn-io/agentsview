//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package mcp

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestGetMessages_BodyCursorRoundTrip(t *testing.T) {
	ts, d := newTestToolset(t)
	const id = "body"
	dbtest.SeedSession(t, d, id, "proj", dbtest.WithMessageCounts(2, 1))
	st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: ts.svc}))
	defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()

	hegel.Test(t, func(ht *hegel.T) {
		unit := hegel.Draw(ht, hegel.Text().Alphabet("aé界\U0001d11e\u0301\"\\\t\n\r<>&\u2028\u2029").MaxSize(24)) + "界&"
		body := unit
		var limit int
		if hegel.Draw(ht, hegel.Booleans()) {
			// Straddle the response limit, including cases needing several
			// byte-limited pages. Exclude the JSON string's two quotes.
			wire, err := json.Marshal(unit)
			require.NoError(ht, err)
			size := 12_000*hegel.Draw(ht, hegel.Integers(1, 3)) + hegel.Draw(ht, hegel.Integers(-500, 1))
			n := len(wire) - 2
			body = strings.Repeat(unit, size/n) + strings.Repeat("x", size%n)
			limit = hegel.Draw(ht, hegel.Integers(1000, 20_000))
		} else {
			limit = hegel.Draw(ht, hegel.Integers(1, utf8.RuneCountInString(unit)-1))
		}
		in := getMessagesIn{SessionID: id, MaxCharsPerMessage: limit,
			TextMode: hegel.Draw(ht, hegel.SampledFrom([]string{"stored", "visible"}))}
		next := new(2)
		switch hegel.Draw(ht, hegel.SampledFrom([]string{"asc", "desc", "around", "end"})) {
		case "asc":
			in.From, in.Limit, in.Direction = new(1), 1, "asc"
		case "desc":
			in.From, in.Limit, in.Direction = new(1), 1, "desc"
			next = new(0)
		case "around":
			in.Around, in.Before, in.After = new(1), new(0), new(0)
		case "end":
			in.From = new(1)
			next = nil
		}
		stored := "[Thinking] private\n" + body
		require.NoError(ht, d.ReplaceSessionMessages(ht.Context(), id, []db.Message{
			dbtest.UserMsg(id, 0, "before"),
			{SessionID: id, Ordinal: 1, Role: "assistant", Content: stored,
				ThinkingText: "private", DialogueText: &body, HasToolUse: true},
		}))
		want := stored
		if in.TextMode == "visible" {
			want = body
		}
		checkMessageBody(ht, ct, in, want, "", next)
	}, hegel.WithTestCases(100), hegel.WithDatabase(""))
}
