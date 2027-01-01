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
	var md strings.Builder
	md.WriteString("# Friction Log — 2026-09-15\n\n## Frustration\n\n")
	md.WriteString("- `agent:claude` `s1` — `" + plainBody + "`\n")
	md.WriteString("- `agent:claude` `s2` — `` " + backtickBody + " ``\n")
	got := RedactMarkdown(md.String())
	assert.NotContains(t, got, key[4:9], "historical frustration Markdown must not expose truncated key body")
	assert.Equal(t, 2, strings.Count(got, "AKIA…"))

	// Rendering from the frozen snapshot masks both shortened 200-rune entries
	// (including lowercase --password passphrases and escaped quotes) and
	// log-prefixed multiline private keys while leaving shorter prose intact.
	passphraseRaw := earlierKey + " " + strings.Repeat("w", 154) + " --password harbor-orchid"
	escapedPassRaw := strings.Repeat("w", 173) + ` --password \"harbor-orchid`
	pemBody := strings.Repeat("QUJDREVGR0hJSktM", 4)
	prefixedPEM := "web-1  | -----BEGIN " + "PRIVATE KEY-----\nweb-1  | " + pemBody + "\nweb-1  | -----END " + "PRIVATE KEY-----"
	shortProse := []string{
		"wtf… parser reported unexpected token: return",
		"wtf • missing key: project",
		"wtf…parser reported unexpected token: EOF",
		"wtf " + earlierKey + " parser reported unexpected token: EOF",
	}
	sigs := []Signal{
		{Kind: KindFrustration, SubjectID: "s1", Text: plainBody},
		{Kind: KindFrustration, SubjectID: "s2", Text: passphraseRaw},
		{Kind: KindFrustration, SubjectID: "s3", Text: escapedPassRaw},
		{Kind: KindError, SubjectID: "s4", ToolName: "Bash", Text: prefixedPEM},
	}
	for i, prose := range shortProse {
		sigs = append(sigs, Signal{Kind: KindFrustration, SubjectID: "sp" + string(rune('1'+i)), Text: prose})
	}
	rendered := string(RenderMarkdown(DigestSnapshot{Date: "2026-09-15", Signals: sigs}))
	assert.NotContains(t, rendered, key[4:9])
	assert.NotContains(t, rendered, "harbor-orchid")
	assert.NotContains(t, rendered, pemBody)
	assert.Contains(t, rendered, "--password …`")
	assert.Contains(t, rendered, `--password \"…`+"`")
	assert.Contains(t, rendered, "[redacted private key block]")
	assert.Contains(t, rendered, "wtf… parser reported unexpected token: return")
	assert.Contains(t, rendered, "wtf • missing key: project")
	assert.Contains(t, rendered, "wtf…parser reported unexpected token: EOF")
	assert.Contains(t, rendered, "wtf AKIA…7G8H parser reported unexpected token: EOF")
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
