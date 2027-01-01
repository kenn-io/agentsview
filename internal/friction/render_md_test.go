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
	// redaction shrank the 200-rune span to 189 runes while leaving a second
	// truncated key or lowercase passphrase unmasked at the end.
	twoKeyRaw := earlierKey + " " + strings.Repeat("z", 169) + " " + key[:9]
	passphraseRaw := earlierKey + " " + strings.Repeat("w", 154) + " --password harbor-orchid"
	shortProse := []string{
		"wtf… parser reported unexpected token: return",
		"wtf • missing key: project",
		"wtf…parser reported unexpected token: EOF",
		"wtf " + earlierKey + " parser reported unexpected token: EOF",
	}

	sigs := []Signal{
		{Kind: KindFrustration, SubjectID: "s1", Text: plainBody},
		{Kind: KindFrustration, SubjectID: "s2", Text: backtickBody},
		{Kind: KindFrustration, SubjectID: "s3", Text: twoKeyRaw},
		{Kind: KindFrustration, SubjectID: "s4", Text: passphraseRaw},
	}
	for i, prose := range shortProse {
		sigs = append(sigs, Signal{Kind: KindFrustration, SubjectID: "sp" + string(rune('1'+i)), Text: prose})
	}

	var md strings.Builder
	md.WriteString("# Friction Log — 2026-09-15\n\n## Frustration\n\n")
	md.WriteString("- `agent:claude` `s1` — " + code(plainBody) + "\n")
	md.WriteString("- `agent:claude` `s2` — " + code(backtickBody) + "\n")
	md.WriteString("- `agent:claude` `s3` — " + code(twoKeyRaw) + "\n")
	md.WriteString("- `agent:claude` `s4` — " + code(passphraseRaw) + "\n")
	for i, prose := range shortProse {
		md.WriteString("- `agent:claude` `sp" + string(rune('1'+i)) + "` — " + code(prose) + "\n")
	}

	got := RedactMarkdownWithSignals(md.String(), sigs)
	assert.NotContains(t, got, key[4:9], "historical frustration Markdown must not expose truncated key body")
	assert.NotContains(t, got, "harbor-orchid", "shortened v11 frustration Markdown must mask truncated --password passphrase")
	assert.Contains(t, got, "--password …`")
	assert.Equal(t, 3, strings.Count(got, "AKIA…\x60")+strings.Count(got, "AKIA… `"))

	// Ordinary shorter prose must keep trailing words after "token:" / "key:".
	assert.Contains(t, got, "wtf… parser reported unexpected token: return")
	assert.Contains(t, got, "wtf • missing key: project")
	assert.Contains(t, got, "wtf…parser reported unexpected token: EOF")
	assert.Contains(t, got, "wtf AKIA…7G8H parser reported unexpected token: EOF")
	for _, prose := range shortProse {
		assert.Contains(t, RedactText(KindFrustration, prose), prose[len(prose)-3:])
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
