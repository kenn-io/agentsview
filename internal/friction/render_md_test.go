package friction

import (
	"fmt"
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

	// Reordered, duplicated, multi-dim, empty-tool/label, and backtick-bearing
	// bullets must all match their snapshot signals and stay masked.
	pemBody2 := strings.Repeat("MTIzNDU2Nzg5MDEy", 4)
	prefixedPEM2 := "api-2  | -----BEGIN " + "PRIVATE KEY-----\napi-2  | " + pemBody2 + "\napi-2  | -----END " + "PRIVATE KEY-----"
	reorderedMD := "## Corrections\n\n" +
		"- `seat:eng` `agent:claude` `machine:dev` ``s`1`` — `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----`\n\n" +
		"## Errors\n\n" +
		"- `s1` / ``my`tool``: `` `cmd` api-2  | -----BEGIN PRIVATE KEY----- api-2  | " + pemBody2 + " api-2  | -----END PRIVATE KEY----- ``\n" +
		"- `s1` / : `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----`\n" +
		"- `s1` / : `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----`\n\n" +
		"## Workarounds\n\n" +
		"- `s1` pattern=`fallback`: `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----`\n\n" +
		"## Patterns\n\n" +
		"- `s1` kind=: `api-2  | -----BEGIN PRIVATE KEY----- api-2  | " + pemBody2 + " api-2  | -----END PRIVATE KEY-----`\n\n" +
		"## Diagnostics\n\n" +
		"- ``worker`1``: `api-2  | -----BEGIN PRIVATE KEY----- api-2  | " + pemBody2 + " api-2  | -----END PRIVATE KEY-----` x4\n" +
		"- ``worker`1``: `api-2  | -----BEGIN PRIVATE KEY----- api-2  | " + pemBody2 + " api-2  | -----END PRIVATE KEY-----` x2\n"
	reorderedSigs := []Signal{
		{Kind: KindDiagnostic, SubjectID: "diagnostic:9", SubjectKind: SubjectDiagnostic, Label: "worker`1", Text: prefixedPEM2},
		{Kind: KindError, SubjectID: "s1", ToolName: "", Text: prefixedPEM},
		{Kind: KindError, SubjectID: "s1", ToolName: "my`tool", Text: "`cmd` " + prefixedPEM2},
		{Kind: KindCorrection, SubjectID: "s`1", Text: prefixedPEM},
		{Kind: KindWorkaround, SubjectID: "s1", Label: "fallback", Evidence: prefixedPEM},
		{Kind: KindPattern, SubjectID: "s1", Label: "", Evidence: prefixedPEM2},
	}
	reorderedGot := RedactMarkdownWithSignals(reorderedMD, reorderedSigs)
	assert.NotContains(t, reorderedGot, pemBody)
	assert.NotContains(t, reorderedGot, pemBody2)
	assert.Equal(t, 8, strings.Count(reorderedGot, "[redacted private key block]"))
	assert.Contains(t, reorderedGot, "- ``worker`1``: `api-2  | [redacted private key block]` x4\n")
	assert.Contains(t, reorderedGot, "- ``worker`1``: `api-2  | [redacted private key block]` x2\n")
	assert.Contains(t, reorderedGot, "- `s1` / ``my`tool``: `` `cmd` api-2  | [redacted private key block] ``\n")
	assert.Equal(t, 2, strings.Count(reorderedGot, "- `s1` / : `web-1  | [redacted private key block]`\n"))

	// Regression 1: signal order must beat exact-over-redacted lookup when a
	// 200-rune v11 frustration signal precedes a shorter signal whose raw text
	// matches the v11-rendered bullet.
	const synthPass = "harbor-orchid-velvet-otter"
	msg1 := "wtf --password " + synthPass + " " + key + " " + strings.Repeat("q", 117) + " --password shortval"
	msg2 := "wtf --password " + synthPass + " AKIA…3R2Q " + strings.Repeat("q", 117) + " --password shortval"
	orderMD := "## Frustration\n\n- `s1` — `" + msg2 + "`\n- `s1` — `" + msg2 + "`\n"
	orderSigs := []Signal{
		{Kind: KindFrustration, SubjectID: "s1", Text: msg1},
		{Kind: KindFrustration, SubjectID: "s1", Text: msg2},
	}
	orderGot := RedactMarkdownWithSignals(orderMD, orderSigs)
	assert.NotContains(t, orderGot, "shortval")
	assert.NotContains(t, orderGot, synthPass)
	assert.Equal(t, 2, strings.Count(orderGot, "--password …`"))

	// Regression 2: a newline between "--password" and its value must still be
	// masked after display sanitization and never restore the secret into a
	// sibling already-masked diagnostic bullet.
	diagNewlineMD := string(RenderMarkdown(DigestSnapshot{
		Date: "2026-09-15",
		Signals: []Signal{
			{Kind: KindDiagnostic, SubjectID: "diagnostic:1", SubjectKind: SubjectDiagnostic, Label: "worker", Text: "--password\n" + synthPass + " " + key},
			{Kind: KindDiagnostic, SubjectID: "diagnostic:2", SubjectKind: SubjectDiagnostic, Label: "worker", Text: "--password …tter AKIA…3R2Q"},
			{Kind: KindDiagnostic, SubjectID: "diagnostic:3", SubjectKind: SubjectDiagnostic, Label: "worker", Text: "--password …tter AKIA…3R2Q"},
		},
	}))
	diagNewlineGot := RedactMarkdownWithSignals(diagNewlineMD, []Signal{
		{Kind: KindDiagnostic, SubjectID: "diagnostic:1", SubjectKind: SubjectDiagnostic, Label: "worker", Text: "--password\n" + synthPass + " " + key},
		{Kind: KindDiagnostic, SubjectID: "diagnostic:2", SubjectKind: SubjectDiagnostic, Label: "worker", Text: "--password …tter AKIA…3R2Q"},
		{Kind: KindDiagnostic, SubjectID: "diagnostic:3", SubjectKind: SubjectDiagnostic, Label: "worker", Text: "--password …tter AKIA…3R2Q"},
	})
	assert.NotContains(t, diagNewlineMD, synthPass)
	assert.NotContains(t, diagNewlineGot, synthPass)
	assert.Contains(t, diagNewlineGot, "- `worker`: `--password …tter AKIA…3R2Q` x2\n")

	// Regression 3: clean snapshot signals stay indexed so an unmasked
	// backtick-bounded flag value still matches via redacted lookup.
	cleanSigMD := "## Errors\n\n- `s1` / `Bash`: `--password " + synthPass + "`\n"
	cleanSigGot := RedactMarkdownWithSignals(cleanSigMD, []Signal{
		{Kind: KindError, SubjectID: "s1", ToolName: "Bash", Text: "--password …tter"},
	})
	assert.NotContains(t, cleanSigGot, synthPass)
	assert.Contains(t, cleanSigGot, "- `s1` / `Bash`: `--password …tter`\n")

	// Regression 4: a v11 diagnostic with a secret in its unmasked source still
	// matches and masks both the source and flattened prefixed private key.
	v11DiagSrcMD := "## Diagnostics\n\n- `worker --password " + synthPass + "`: `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----` x1\n"
	v11DiagSrcGot := RedactMarkdownWithSignals(v11DiagSrcMD, []Signal{
		{Kind: KindDiagnostic, SubjectID: "diagnostic:1", SubjectKind: SubjectDiagnostic, Label: "worker --password " + synthPass, Text: prefixedPEM},
	})
	assert.NotContains(t, v11DiagSrcGot, synthPass)
	assert.NotContains(t, v11DiagSrcGot, pemBody)
	assert.Contains(t, v11DiagSrcGot, "- `worker --password …tter`: `web-1  | [redacted private key block]` x1\n")

	// Regression 5: reversed signal order (shorter 189-rune signal before
	// 200-rune truncated signal) must still prefer the truncated mask.
	revOrderGot := RedactMarkdownWithSignals(orderMD, []Signal{
		{Kind: KindFrustration, SubjectID: "s1", Text: msg2},
		{Kind: KindFrustration, SubjectID: "s1", Text: msg1},
	})
	assert.NotContains(t, revOrderGot, "shortval")
	assert.NotContains(t, revOrderGot, synthPass)
	assert.Equal(t, 2, strings.Count(revOrderGot, "--password …`"))

	// Regression 6: v11 diagnostic whose source was partially masked by v11
	// (K masked, --password P left unmasked) still matches and masks both.
	partialSrcMD := "## Diagnostics\n\n- `--password " + synthPass + " AKIA…3R2Q`: `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----` x1\n"
	partialSrcGot := RedactMarkdownWithSignals(partialSrcMD, []Signal{
		{Kind: KindDiagnostic, SubjectID: "diagnostic:1", SubjectKind: SubjectDiagnostic, Label: "--password " + synthPass + " " + key, Text: prefixedPEM},
	})
	assert.NotContains(t, partialSrcGot, synthPass)
	assert.NotContains(t, partialSrcGot, pemBody)
	assert.Contains(t, partialSrcGot, "- `--password …tter AKIA…3R2Q`: `web-1  | [redacted private key block]` x1\n")

	// Regression 7: v11 diagnostic with a dotted token whose first segment was
	// masked by v11 (leaving the second segment unmasked) is fully masked in
	// both message and source label, without overwriting unrelated literal
	// ellipsis text (e.g. "token=…formatter") that happens to share the last
	// four runes even when multiple snapshot signals collide on "token=…tter".
	dottedRaw := "token=R7kwLpzO1mtz3XqjN80vZLwt." + synthPass
	dottedRaw2 := "token=M2pxQ9nW4kvy7BcdK51wTNrs." + synthPass
	dottedMD := "## Diagnostics\n\n" +
		"- `token=…ZLwt." + synthPass + "`: `token=…ZLwt." + synthPass + "` x1\n" +
		"- `worker`: `token=…formatter` x1\n" +
		"- `token=…formatter`: `plain message` x1\n"
	dottedGot := RedactMarkdownWithSignals(dottedMD, []Signal{
		{Kind: KindDiagnostic, SubjectID: "diagnostic:1", SubjectKind: SubjectDiagnostic, Label: dottedRaw, Text: dottedRaw},
		{Kind: KindDiagnostic, SubjectID: "diagnostic:2", SubjectKind: SubjectDiagnostic, Label: "worker", Text: dottedRaw},
		{Kind: KindDiagnostic, SubjectID: "diagnostic:3", SubjectKind: SubjectDiagnostic, Label: "worker", Text: dottedRaw2},
		{Kind: KindDiagnostic, SubjectID: "diagnostic:4", SubjectKind: SubjectDiagnostic, Label: dottedRaw, Text: "plain message"},
	})
	assert.NotContains(t, dottedGot, synthPass)
	assert.Contains(t, dottedGot, "- `token=…tter`: `token=…tter` x1\n")
	assert.Contains(t, dottedGot, "- `worker`: `token=…formatter` x1\n")
	assert.Contains(t, dottedGot, "- `token=…formatter`: `plain message` x1\n")

	// Regression 7b: mixed v11 assignment dotted token with v12-only CLI flag
	// ("--token ...") or underscore-prefixed key ("_authToken=...") in either
	// order — v11 only partially masked the letter-started '=' assignment and
	// left the v12-only forms raw, so read-time masking must mask both.
	const synthPass2 = "berry-kiwi-peach-plum"
	cliDotted := "--token M2pxQ9nW4kvy7BcdK51wTNrs." + synthPass2
	underDotted := "_authToken=M2pxQ9nW4kvy7BcdK51wTNrs." + synthPass2
	mixedRaw1 := dottedRaw + " " + cliDotted
	mixedRaw2 := cliDotted + " " + dottedRaw
	mixedRaw3 := dottedRaw + " " + underDotted
	mixedRaw4 := underDotted + " " + dottedRaw
	mixedMD := "## Diagnostics\n\n" +
		"- `worker`: `token=…ZLwt." + synthPass + " " + cliDotted + "` x1\n" +
		"- `worker`: `" + cliDotted + " token=…ZLwt." + synthPass + "` x1\n" +
		"- `worker`: `token=…ZLwt." + synthPass + " " + underDotted + "` x1\n" +
		"- `worker`: `" + underDotted + " token=…ZLwt." + synthPass + "` x1\n"
	mixedGot := RedactMarkdownWithSignals(mixedMD, []Signal{
		{Kind: KindDiagnostic, SubjectID: "diagnostic:1", SubjectKind: SubjectDiagnostic, Label: "worker", Text: mixedRaw1},
		{Kind: KindDiagnostic, SubjectID: "diagnostic:2", SubjectKind: SubjectDiagnostic, Label: "worker", Text: mixedRaw2},
		{Kind: KindDiagnostic, SubjectID: "diagnostic:3", SubjectKind: SubjectDiagnostic, Label: "worker", Text: mixedRaw3},
		{Kind: KindDiagnostic, SubjectID: "diagnostic:4", SubjectKind: SubjectDiagnostic, Label: "worker", Text: mixedRaw4},
	})
	assert.NotContains(t, mixedGot, synthPass)
	assert.NotContains(t, mixedGot, synthPass2)
	assert.Contains(t, mixedGot, "- `worker`: `token=…tter --token …plum` x1\n")
	assert.Contains(t, mixedGot, "- `worker`: `--token …plum token=…tter` x1\n")
	assert.Contains(t, mixedGot, "- `worker`: `token=…tter _authToken=…plum` x1\n")
	assert.Contains(t, mixedGot, "- `worker`: `_authToken=…plum token=…tter` x1\n")

	// Regression 8: backtick-bounded flag secret is masked even with an empty
	// snapshot or an unrelated snapshot signal.
	assert.Equal(t, "## Errors\n\n- `s1` / `Bash`: `--password …tter`\n", RedactMarkdownWithSignals(cleanSigMD, nil))
	unrelatedGot := RedactMarkdownWithSignals(cleanSigMD, []Signal{
		{Kind: KindError, SubjectID: "s1", ToolName: "Bash", Text: "exit status …"},
	})
	assert.Equal(t, "## Errors\n\n- `s1` / `Bash`: `--password …tter`\n", unrelatedGot)

	// Regression 9: v12 RenderMarkdown masks 200-rune newline-split truncated
	// frustration secrets at build time so read-time v12 skip stays safe, while
	// preserving ordinary non-truncated prose that contains both an ellipsis
	// and a newline.
	nlTrunc := "wtf --password\n" + synthPass + " " + strings.Repeat("q", 138) + " --password\nshortval"
	nlProse := "wtf…\nparser reported unexpected token: return"
	nlMD := string(RenderMarkdown(DigestSnapshot{
		Date: "2026-09-15",
		Signals: []Signal{
			{Kind: KindFrustration, SubjectID: "s1", Text: nlTrunc},
			{Kind: KindFrustration, SubjectID: "s2", Text: nlProse},
		},
	}))
	assert.NotContains(t, nlMD, synthPass)
	assert.NotContains(t, nlMD, "shortval")
	assert.Contains(t, nlMD, "- `s1` — `wtf --password …tter "+strings.Repeat("q", 138)+" --password …`\n")
	assert.Contains(t, nlMD, "- `s2` — `wtf… parser reported unexpected token: return`\n")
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

func BenchmarkRedactMarkdownWithSignals(b *testing.B) {
	for _, tc := range []struct {
		name     string
		errors   int
		sessions int
		mode     string
	}{
		{name: "500_errors_1_session", errors: 500, sessions: 1},
		{name: "500_errors_20_sessions", errors: 500, sessions: 20},
		{name: "500_secret_errors_1_session", errors: 500, sessions: 1, mode: "pem"},
		{name: "500_colliding_redacted_1_session", errors: 500, sessions: 1, mode: "colliding"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			sigs := make([]Signal, tc.errors)
			var md strings.Builder
			md.WriteString("---\ndate: 2026-09-15\n---\n\n# Friction Log — 2026-09-15\n\n## Errors\n\n")
			pemBody := strings.Repeat("QUJDREVGR0hJSktM", 4)
			for i := range tc.errors {
				subj := fmt.Sprintf("session-%02d", i%tc.sessions)
				var raw, rendered string
				switch tc.mode {
				case "pem":
					raw = fmt.Sprintf("web-%d  | -----BEGIN PRIVATE KEY-----\nweb-%d  | %s\nweb-%d  | -----END PRIVATE KEY-----", i, i, pemBody, i)
					rendered = fmt.Sprintf("web-%d  | -----BEGIN PRIVATE KEY----- web-%d  | %s web-%d  | -----END PRIVATE KEY-----", i, i, pemBody, i)
				case "colliding":
					raw = fmt.Sprintf("--password\nharbor-orchid-%05d-velvet-otter AKIA9X8W7V6U5T4S3R2Q", i)
					rendered = fmt.Sprintf("--password harbor-orchid-%05d-velvet-otter AKIA…3R2Q", i)
				default:
					raw = fmt.Sprintf("command exited with status %d while running build step %d", i%127+1, i)
					rendered = raw
				}
				sigs[i] = Signal{Kind: KindError, SubjectID: subj, ToolName: "Bash", Text: raw}
				fmt.Fprintf(&md, "- `%s` / `Bash`: `%s`\n", subj, rendered)
			}
			doc := md.String()
			b.ResetTimer()
			for b.Loop() {
				_ = RedactMarkdownWithSignals(doc, sigs)
			}
		})
	}
}
