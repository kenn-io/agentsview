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

	// Masking stored v11 Markdown with its frozen snapshot signals masks both
	// flattened log-prefixed multiline private keys and shortened 200-rune
	// entries while keeping stored Markdown intact when signals are empty.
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
		{Kind: KindDiagnostic, SubjectID: "diagnostic:1", SubjectKind: SubjectDiagnostic, Label: "worker", Text: prefixedPEM},
	}
	for i, prose := range shortProse {
		sigs = append(sigs, Signal{Kind: KindFrustration, SubjectID: "sp" + string(rune('1'+i)), Text: prose})
	}
	storedV11 := "---\ndate: 2026-09-15\nlegacy_field: kept\n---\n\n# Friction Log — 2026-09-15\n\n## Errors\n\n" +
		"- `s4` / `Bash`: `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----`\n\n" +
		"## Frustration\n\n" +
		"- `s1` — `" + plainBody + "`\n" +
		"- `s2` — `AKIA…7G8H " + strings.Repeat("w", 154) + " --password harbor-orchid`\n" +
		"- `s3` — `" + escapedPassRaw + "`\n" +
		"- `sp1` — `" + shortProse[0] + "`\n" +
		"- `sp2` — `" + shortProse[1] + "`\n" +
		"- `sp3` — `" + shortProse[2] + "`\n" +
		"- `sp4` — `wtf AKIA…7G8H parser reported unexpected token: EOF`\n\n" +
		"## Diagnostics\n\n" +
		"- `worker`: `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----` x1\n"
	masked := RedactMarkdownWithSignals(storedV11, sigs)
	assert.Contains(t, masked, "legacy_field: kept\n", "stored Markdown frontmatter must stay intact")
	assert.NotContains(t, masked, key[4:9])
	assert.NotContains(t, masked, "harbor-orchid")
	assert.NotContains(t, masked, pemBody)
	assert.Contains(t, masked, "--password …`")
	assert.Contains(t, masked, `--password \"…`+"`")
	assert.Equal(t, 2, strings.Count(masked, "[redacted private key block]"))
	assert.Contains(t, masked, "- `worker`: `web-1  | [redacted private key block]` x1\n")
	assert.Contains(t, masked, "wtf… parser reported unexpected token: return")
	assert.Contains(t, masked, "wtf • missing key: project")
	assert.Contains(t, masked, "wtf…parser reported unexpected token: EOF")
	assert.Contains(t, masked, "wtf AKIA…7G8H parser reported unexpected token: EOF")

	// Empty snapshot signals must keep stored Markdown content intact.
	cleanStored := "---\ndate: 2026-09-15\nsignals_captured: 1\n---\n\n## Errors\n\n- `s1` / `Bash`: `exit status 1`\n"
	assert.Equal(t, cleanStored, RedactMarkdownWithSignals(cleanStored, nil))

	// A partial snapshot sharing a subject ID must not overwrite an unrelated bullet,
	// even when the unrelated bullet ends with a literal ellipsis ("…").
	partialMD := "## Errors\n\n- `s1` / `Bash`: `exit status 1`\n- `s1` / `Bash`: `exit status …`\n- `s1` / `Bash`: `exit status 2`\n"
	partialSigs := []Signal{{Kind: KindError, SubjectID: "s1", ToolName: "Bash", Text: "exit status 2"}}
	assert.Equal(t, partialMD, RedactMarkdownWithSignals(partialMD, partialSigs))

	// A literal ellipsis or already-masked bullet before a flattened prefixed
	// private key must not consume or shadow the private key's snapshot signal
	// in either Diagnostics or Errors.
	diagPartialMD := "## Diagnostics\n\n" +
		"- `worker`: `web-1  | …` x1\n" +
		"- `worker`: `web-1  | [redacted private key block]` x1\n" +
		"- `worker`: `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----` x2\n"
	diagPartialSigs := []Signal{{Kind: KindDiagnostic, SubjectID: "diagnostic:2", SubjectKind: SubjectDiagnostic, Label: "worker", Text: prefixedPEM}}
	diagGot := RedactMarkdownWithSignals(diagPartialMD, diagPartialSigs)
	assert.Contains(t, diagGot, "- `worker`: `web-1  | …` x1\n")
	assert.Contains(t, diagGot, "- `worker`: `web-1  | [redacted private key block]` x1\n")
	assert.Contains(t, diagGot, "- `worker`: `web-1  | [redacted private key block]` x2\n")
	assert.NotContains(t, diagGot, pemBody)

	errPartialMD := "## Errors\n\n" +
		"- `s1` / `Bash`: `web-1  | [redacted private key block]`\n" +
		"- `s1` / `Bash`: `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----`\n"
	errPartialSigs := []Signal{{Kind: KindError, SubjectID: "s1", ToolName: "Bash", Text: prefixedPEM}}
	errGot := RedactMarkdownWithSignals(errPartialMD, errPartialSigs)
	assert.Equal(t, 2, strings.Count(errGot, "- `s1` / `Bash`: `web-1  | [redacted private key block]`\n"))
	assert.NotContains(t, errGot, pemBody)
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
