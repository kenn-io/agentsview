package friction

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSkippedDigestSessions(t *testing.T) {
	snap := DigestSnapshot{SessionsScanned: 1, SessionsSkipped: []string{"s-1", "s-`two`"}}
	md := string(RenderMarkdown(snap))
	assert.Contains(t, md, "sessions_skipped: 2\n")
	assert.Contains(t, md, "## Skipped (over review budget)\n\n- `s-1`\n- `` s-`two` ``\n")
	summary := string(RenderSummaryJSON(snap))
	assert.Contains(t, summary, `"sessions_scanned": 1`)
	assert.Contains(t, summary, `"sessions_skipped": 2`)
}

func TestRenderMarkdownMasksSecrets(t *testing.T) {
	// The detector needs the line breaks that rendering removes.
	key := "-----BEGIN " + "PRIVATE KEY-----\n" + strings.Repeat("QUJDREVGR0hJSktM", 5) + "\n"
	md := string(RenderMarkdown(DigestSnapshot{Signals: []Signal{
		{Kind: KindError, SubjectID: "s-1", ToolName: "Bash", Text: "cat failed:\n" + key},
	}}))
	assert.Contains(t, md, "cat failed:")
	assert.NotContains(t, md, "QUJDREVGR0hJSktM")
}

func TestRedactMarkdownMasksHistoricalFrustrationPartialKey(t *testing.T) {
	key := "AKIA9X8W7V6U5T4S3R2Q"
	earlierKey := "AKIA1A2B3C4D5E6F7G8H"
	// Legacy v11 frustration entries were cut at 200 runes without TruncatedMarker.
	plainBody := strings.Repeat("x", 190) + " " + key[:9]
	backtickBody := "`cmd` " + strings.Repeat("y", 184) + " " + key[:9]
	// When a v11 frustration line contained an earlier full key, code()'s
	// redaction shrank the 200-rune span to 189 runes while leaving the second
	// truncated key unmasked at the end.
	twoKeyRaw := earlierKey + " " + strings.Repeat("z", 169) + " " + key[:9]
	shortenedBody := code(twoKeyRaw)
	md := "# Friction Log — 2026-09-15\n\n## Frustration\n\n" +
		"- `agent:claude` `s1` — `" + plainBody + "`\n" +
		"- `agent:claude` `s2` — `` " + backtickBody + " ``\n" +
		"- `agent:claude` `s3` — " + shortenedBody + "\n"
	got := RedactMarkdown(md)
	assert.NotContains(t, got, key[4:9], "historical frustration Markdown must not expose truncated key body")
	assert.Equal(t, 3, strings.Count(got, "AKIA…\x60")+strings.Count(got, "AKIA… `"))

	// Ordinary prose containing ellipses, bullets, or even an earlier masked
	// key must not mask non-secret lowercase words after "token:" or "key:".
	for _, prose := range []string{
		"wtf… parser reported unexpected token: return",
		"wtf • missing key: project",
		"wtf AKIA…7G8H parser reported unexpected token: return",
	} {
		assert.Equal(t, prose, RedactText(KindFrustration, prose))
		line := "# Friction Log — 2026-09-15\n\n## Frustration\n\n- `agent:claude` `s4` — `" + prose + "`\n"
		assert.Equal(t, line, RedactMarkdown(line))
	}
}

func TestCode(t *testing.T) {
	for _, tt := range []struct {
		name string
		text string
		want string
	}{
		{"empty", "", ""},
		{"embedded backticks", "use `pwd` now", "``use `pwd` now``"},
		{"boundary backticks", "`Bash` x3 identical arguments", "`` `Bash` x3 identical arguments ``"},
		{"trailing backtick", "run `pwd`", "`` run `pwd` ``"},
		{"longest run", "a``b```c", "````a``b```c````"},
		{"boundary spaces", "  text  ", "`   text   `"},
		{"leading space", " text", "` text`"},
		{"only spaces", "   ", "`   `"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, code(tt.text))
		})
	}
}
