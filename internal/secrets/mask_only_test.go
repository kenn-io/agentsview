package secrets

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAlnum  = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	testBase64 = testAlnum + "+/"
)

// fakeSecret returns n characters of alphabet, the same for the same seed.
// Test values are generated so no secret-shaped literal sits in this file.
func fakeSecret(seed uint32, n int, alphabet string) string {
	b := make([]byte, n)
	for i := range b {
		seed = seed*1664525 + 1013904223
		b[i] = alphabet[(seed>>16)%uint32(len(alphabet))]
	}
	return string(b)
}

// fakeKeyLines returns n lines of a private key's body, 64 characters each.
func fakeKeyLines(n int) []string {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = fakeSecret(uint32(100+i), 64, testBase64)
	}
	return lines
}

// pemLine returns a key block's BEGIN or END line for label, as in
// pemLine("BEGIN", "RSA PRIVATE KEY"). Tests assemble the line so that no
// whole marker is written in this file.
func pemLine(edge, label string) string {
	return "-----" + edge + " " + label + "-----"
}

func TestRedactMasksPrivateKeyWithoutEndLine(t *testing.T) {
	lines := fakeKeyLines(4)
	body := strings.Join(lines, "\n")
	open := pemLine("BEGIN", "RSA PRIVATE KEY") + "\n" + body
	tests := map[string]struct {
		text string
		want string
	}{
		"cut after a full line": {
			text: open + "\n(output truncated)",
			want: "[redacted private key block]\n(output truncated)",
		},
		"cut mid line 30 chars": {
			text: open + "\n" + fakeSecret(200, 30, testBase64),
			want: "[redacted private key block]",
		},
		"cut mid line 1 char": {
			text: open + "\n" + fakeSecret(202, 1, testBase64),
			want: "[redacted private key block]",
		},
		"cut mid line 10 chars with trailing text": {
			text: open + "\n" + fakeSecret(203, 10, testBase64) + "\n(output truncated)",
			want: "[redacted private key block]\n(output truncated)",
		},
		"cut mid line 15 chars with padding": {
			text: open + "\n" + fakeSecret(204, 13, testAlnum) + "==",
			want: "[redacted private key block]",
		},
		"crlf line ends": {
			text: strings.ReplaceAll(open+"\n", "\n", "\r\n"),
			want: "[redacted private key block]\r\n",
		},
		"legacy headers": {
			text: pemLine("BEGIN", "RSA PRIVATE KEY") + "\nProc-Type: 4,ENCRYPTED\n" +
				"DEK-Info: AES-128-CBC,0123456789ABCDEF\n\n" + body,
			want: "[redacted private key block]",
		},
		"escaped in a cut-off JSON line": {
			text: `{"key": "` + strings.ReplaceAll(open+"\n"+fakeSecret(205, 8, testBase64), "\n", `\n`) + `"`,
			want: `{"key": "[redacted private key block]"`,
		},
		"short lowercase prose":   {text: open + "\ncompleted", want: "[redacted private key block]\ncompleted"},
		"short capitalized prose": {text: open + "\nDone", want: "[redacted private key block]\nDone"},
		"ellipsis":                {text: open + "\nZ9aBcD7e...", want: "[redacted private key block]..."},
		"prose after unclosed block is not consumed as short tail": {
			text: open + "\nthen the body follows on the next lines.",
			want: "[redacted private key block]\nthen the body follows on the next lines.",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := Redact(tc.text)
			assert.Equal(t, tc.want, got)
			for _, line := range lines {
				assert.NotContains(t, got, line, "Redact leaked a line of the key")
			}
			assert.Contains(t, got, "[redacted private key block]")
		})
	}
}

func TestRedactJSONMasksPrivateKeyWithoutEndLine(t *testing.T) {
	lines := fakeKeyLines(4)
	raw, err := json.Marshal(map[string]string{
		"content": pemLine("BEGIN", "OPENSSH PRIVATE KEY") + "\n" + strings.Join(lines, "\n") + "\n(output truncated)",
	})
	require.NoError(t, err)

	got := RedactJSON(string(raw))
	require.True(t, json.Valid([]byte(got)), "RedactJSON must keep the value valid JSON: %s", got)
	for _, line := range lines {
		assert.NotContains(t, got, line, "RedactJSON leaked a line of the key")
	}
}

func TestRedactWindowMasksPrivateKeyWithoutEndLine(t *testing.T) {
	lines := fakeKeyLines(4)
	full := "see key " + pemLine("BEGIN", "RSA PRIVATE KEY") + "\n" + strings.Join(lines, "\n") + "\n(output truncated)"
	lo := strings.Index(full, lines[1]) - 10

	got := RedactWindow(full, lo, lo+30)
	assert.NotContains(t, got, lines[0][54:], "RedactWindow leaked key material at the start")
	assert.NotContains(t, got, lines[1][:19], "RedactWindow leaked key material at the end")
	assert.Contains(t, got, "[redacted private key block]")
}

func TestRedactMasksPGPPrivateKeyBlock(t *testing.T) {
	lines := fakeKeyLines(3)
	block := pemLine("BEGIN", "PGP PRIVATE KEY BLOCK") + "\nVersion: Example 1.0\n\n" +
		strings.Join(lines, "\n") + "\n" + fakeSecret(201, 10, testAlnum) + "==\n=AbC1\n" +
		pemLine("END", "PGP PRIVATE KEY BLOCK")

	assert.Equal(t, "[redacted private key block]\nafter", Redact(block+"\nafter"))
	assert.Empty(t, Scan(block), "a mask-only shape must not become a finding")
}

func TestRedactKeepsPrivateKeyMarkersWithoutAKeyBody(t *testing.T) {
	body := strings.Join(fakeKeyLines(3), "\n")
	for _, text := range []string{
		"the phrase " + pemLine("BEGIN", "RSA PRIVATE KEY") + " marks where a key starts",
		pemLine("BEGIN", "OPENSSH PRIVATE KEY") + "\nthen the body follows on the next lines of the file.",
		pemLine("BEGIN", "PRIVATE KEY") + "\n...\n" + pemLine("END", "PRIVATE KEY"),
		pemLine("BEGIN", "PRIVATE KEY") + "\nMIIEvQIBADANBgkqhkiG9w0B\n",
		pemLine("BEGIN", "PUBLIC KEY") + "\n" + body + "\n" + pemLine("END", "PUBLIC KEY"),
		pemLine("BEGIN", "CERTIFICATE") + "\n" + body,
	} {
		assert.Equal(t, text, Redact(text))
	}
}

func TestRedactMasksURLPasswordsTheBasicAuthRuleReadsShort(t *testing.T) {
	password := fakeSecret(3, 16, testAlnum)
	first, second := fakeSecret(4, 9, testAlnum), fakeSecret(5, 9, testAlnum)

	assert.Equal(t, "REDIS_URL=redis://:…@cache.internal:6379/0",
		Redact("REDIS_URL=redis://:"+password+"@cache.internal:6379/0"),
		"a password with no user name before it")
	assert.Equal(t, "REDIS_URL=redis://:…@cache.internal:6379/0",
		Redact("REDIS_URL=redis://:"+first+":"+second+"@cache.internal:6379/0"),
		"a password with no user name and a colon in it")
	assert.Equal(t, "REDIS_URL=redis://:…@cache.internal:6379/0",
		Redact("REDIS_URL=redis://:"+first+":"+second+"@"+password+"@cache.internal:6379/0"),
		"a password with no user name, a colon, and an unescaped @ in it")
	assert.Equal(t, "https://alice:…@example.invalid/x",
		Redact("https://alice:"+first+"@"+second+"@example.invalid/x"),
		"a password with an unescaped @ in it")
	assert.Equal(t, "https://alice:…@example.invalid/x",
		Redact("https://alice:"+first+":"+second+"@example.invalid/x"),
		"a password with a colon in it")

	for _, text := range []string{
		"http://localhost:8080/path",
		"https://example.invalid:8443/users/@me",
		"ssh://git@example.invalid/owner/repo.git",
		"https://:8443?email=foo@example.invalid",
		"https://:8443#section@top",
		`{"url":"http://localhost:8080","email":"user@example.invalid"}`,
	} {
		assert.Equal(t, text, Redact(text))
	}
	// Ensure mask-only rule itself does not treat @ in query/fragment as userinfo.
	// (The pre-existing basic-auth-url rule in rules.go already flags host:port?a=b@c.)
	for _, text := range []string{
		"https://example.invalid:8443?email=foo@example.invalid",
		"https://example.invalid:8443#section@top",
	} {
		assert.Empty(t, scanMaskOnly(text), "basic-auth-url-userinfo must not match %q", text)
	}
}

func TestRedactMasksAWSKeyJoinedByUnderscore(t *testing.T) {
	const key = "AKIA" + "7QHWN2DKR4FYPLJM"
	const secondKey = "ASIA" + "9MNOP3QRS5TUV6WX"
	for _, text := range []string{
		"aws_" + key,
		key + "_old",
		"creds_" + key + "_backup.csv",
		key + "_" + secondKey,
	} {
		got := Redact(text)
		assert.NotContains(t, got, key, "Redact leaked the key in %q", text)
		assert.Contains(t, got, key[:4]+"…"+key[16:])
		if strings.Contains(text, secondKey) {
			assert.NotContains(t, got, secondKey, "Redact leaked adjacent key in %q", text)
			assert.Contains(t, got, secondKey[:4]+"…"+secondKey[16:])
		}
	}
	for _, text := range []string{"x" + key, key + "x9"} {
		assert.Equal(t, text, Redact(text), "a longer run of letters and digits is not a key")
	}
}

func TestRedactMasksOpaqueBearerToken(t *testing.T) {
	token := fakeSecret(6, 40, testAlnum)
	tail := fakeSecret(8, 30, testAlnum)
	for _, text := range []string{
		"Authorization: Bearer " + token,
		"Authorization: bEaReR " + token,
		"Authorization: Bearer 0123456789abcdefghijklmnopqrstuv",
		"Authorization: Bearer aBcDeFgHiJkLmNoPqRsTuVwX",
		"Authorization: Bearer 8q7xabcdef2m9v5k3p4r6w1z0",
		`curl -H "authorization: bearer ` + fakeSecret(7, 6, testAlnum) + "+x/" + tail + `=="`,
	} {
		got := Redact(text)
		assert.NotContains(t, got, token)
		assert.NotContains(t, got, tail)
		assert.NotEqual(t, text, got)
	}
	for _, text := range []string{
		"Bearer authentication is required for this endpoint",
		"Authorization: Bearer <token>",
		"Authorization: Bearer YOUR_ACCESS_TOKEN_GOES_HERE",
		"Authorization: Bearer token0000000000000000000000",
	} {
		assert.Equal(t, text, Redact(text))
	}
}

func TestRedactClosedPrivateKeyOnce(t *testing.T) {
	block := pemLine("BEGIN", "RSA PRIVATE KEY") + "\n" + strings.Join(fakeKeyLines(2), "\n") + "\n" + pemLine("END", "RSA PRIVATE KEY")
	assert.Equal(t, "[redacted private key block]", Redact(block))
}

func TestPrefixedPrivateKeyBlocks(t *testing.T) {
	t.Parallel()
	lines := fakeKeyLines(3)
	ecLast := fakeSecret(250, 54, testBase64) + "=="
	ed25519Line := fakeSecret(251, 64, testBase64)

	prefixLines := func(prefix string, ls []string) string {
		var b strings.Builder
		for i, l := range ls {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(prefix)
			b.WriteString(l)
		}
		return b.String()
	}

	t.Run("docker compose EC P-256", func(t *testing.T) {
		t.Parallel()
		block := prefixLines("web-1  | ", []string{
			pemLine("BEGIN", "PRIVATE KEY"),
			lines[0],
			lines[1],
			ecLast,
			pemLine("END", "PRIVATE KEY"),
		})
		assert.Equal(t, "web-1  | [redacted private key block]", Redact(block))
		got := Scan(block)
		require.Len(t, got, 1)
		assert.Equal(t, "private-key-block", got[0].Rule)
		assert.Equal(t, ConfidenceDefinite, got[0].Confidence)
		assert.Len(t, ScanDefinite(block), 1)
	})

	t.Run("docker compose Ed25519 single-line body", func(t *testing.T) {
		t.Parallel()
		block := prefixLines("web-1  | ", []string{
			pemLine("BEGIN", "PRIVATE KEY"),
			ed25519Line,
			pemLine("END", "PRIVATE KEY"),
		})
		assert.Equal(t, "web-1  | [redacted private key block]", Redact(block))
		require.Len(t, ScanDefinite(block), 1)
	})

	t.Run("fixed timestamp prefix", func(t *testing.T) {
		t.Parallel()
		block := prefixLines("2026-12-28T08:00:00Z ", []string{
			pemLine("BEGIN", "EC PRIVATE KEY"),
			lines[0],
			lines[1],
			ecLast,
			pemLine("END", "EC PRIVATE KEY"),
		})
		assert.Equal(t, "2026-12-28T08:00:00Z [redacted private key block]", Redact(block))
		require.Len(t, ScanDefinite(block), 1)
	})

	t.Run("advancing millisecond timestamps", func(t *testing.T) {
		t.Parallel()
		block := strings.Join([]string{
			"2026-12-28T08:00:00.101Z " + pemLine("BEGIN", "PRIVATE KEY"),
			"2026-12-28T08:00:00.102Z " + lines[0],
			"2026-12-28T08:00:00.103Z " + lines[1],
			"2026-12-28T08:00:00.104Z " + ecLast,
			"2026-12-28T08:00:00.105Z " + pemLine("END", "PRIVATE KEY"),
		}, "\n")
		assert.Equal(t, "2026-12-28T08:00:00.101Z [redacted private key block]", Redact(block))
		require.Len(t, ScanDefinite(block), 1)
	})

	t.Run("prefixed legacy encrypted PEM with headers", func(t *testing.T) {
		t.Parallel()
		for _, sep := range []string{"web-1  |", "web-1  | ", "web-1  |   "} {
			block := strings.Join([]string{
				"web-1  | " + pemLine("BEGIN", "RSA PRIVATE KEY"),
				"web-1  | Proc-Type: 4,ENCRYPTED",
				"web-1  | DEK-Info: AES-128-CBC,0123456789ABCDEF",
				sep,
				"web-1  | " + lines[0],
				"web-1  | " + lines[1],
				"web-1  | " + pemLine("END", "RSA PRIVATE KEY"),
			}, "\n")
			assert.Equal(t, "web-1  | [redacted private key block]", Redact(block), "sep=%q", sep)
			require.Len(t, ScanDefinite(block), 1, "sep=%q", sep)
		}
	})

	t.Run("blockquote and diff prefixes", func(t *testing.T) {
		t.Parallel()
		for _, pre := range []string{"> ", "-"} {
			block := prefixLines(pre, []string{
				pemLine("BEGIN", "PRIVATE KEY"),
				lines[0],
				lines[1],
				pemLine("END", "PRIVATE KEY"),
			})
			assert.Equal(t, pre+"[redacted private key block]", Redact(block))
			require.Len(t, ScanDefinite(block), 1)
		}
	})

	t.Run("prefixed truncated key and PGP block", func(t *testing.T) {
		t.Parallel()
		truncated := prefixLines("web-1  | ", []string{
			pemLine("BEGIN", "PRIVATE KEY"),
			lines[0],
			lines[1],
		}) + "\nweb-1  | (output truncated)"
		assert.Equal(t, "web-1  | [redacted private key block]\nweb-1  | (output truncated)", Redact(truncated))

		// Ellipsis on a prefixed payload line masks the key material and keeps "...".
		ellipsisSingle := "web-1  | " + pemLine("BEGIN", "PRIVATE KEY") + "\nweb-1  | " + lines[0][:60] + "..."
		assert.Equal(t, "web-1  | [redacted private key block]...", Redact(ellipsisSingle))

		ellipsisMulti := "web-1  | " + pemLine("BEGIN", "PRIVATE KEY") + "\nweb-1  | " + lines[0] + "\nweb-1  | " + lines[1][:12] + "…"
		assert.Equal(t, "web-1  | [redacted private key block]…", Redact(ellipsisMulti))

		pgp := strings.Join([]string{
			"web-1  | " + pemLine("BEGIN", "PGP PRIVATE KEY BLOCK"),
			"web-1  | Version: Example 1.0",
			"web-1  | ",
			"web-1  | " + lines[0],
			"web-1  | " + lines[1],
			"web-1  | abcd",
			"web-1  | =AbC1",
			"web-1  | " + pemLine("END", "PGP PRIVATE KEY BLOCK"),
		}, "\n")
		assert.Equal(t, "web-1  | [redacted private key block]", Redact(pgp))

		// Trailing lowercase prose word after a truncated key must stay unmasked.
		truncWithProse := strings.Join([]string{
			"web-1  | " + pemLine("BEGIN", "PRIVATE KEY"),
			"web-1  | " + lines[0],
			"web-1  | " + lines[1],
			"web-1  | done",
			"web-1  | restarting service",
		}, "\n")
		assert.Equal(t, "web-1  | [redacted private key block]\nweb-1  | done\nweb-1  | restarting service", Redact(truncWithProse))

		// Advancing millisecond timestamps with armor headers and timestamp-only blank separator.
		tsEncrypted := strings.Join([]string{
			"2026-12-28T08:00:00.101Z " + pemLine("BEGIN", "RSA PRIVATE KEY"),
			"2026-12-28T08:00:00.102Z Proc-Type: 4,ENCRYPTED",
			"2026-12-28T08:00:00.103Z DEK-Info: AES-128-CBC,0123456789ABCDEF",
			"2026-12-28T08:00:00.104Z",
			"2026-12-28T08:00:00.105Z " + lines[0],
			"2026-12-28T08:00:00.106Z " + lines[1],
			"2026-12-28T08:00:00.107Z " + pemLine("END", "RSA PRIVATE KEY"),
		}, "\n")
		assert.Equal(t, "2026-12-28T08:00:00.101Z [redacted private key block]", Redact(tsEncrypted))
		require.Len(t, ScanDefinite(tsEncrypted), 1)

		tsPGP := strings.Join([]string{
			"2026-12-28T08:00:00.101Z " + pemLine("BEGIN", "PGP PRIVATE KEY BLOCK"),
			"2026-12-28T08:00:00.102Z Version: Example 1.0",
			"2026-12-28T08:00:00.103Z",
			"2026-12-28T08:00:00.104Z " + lines[0],
			"2026-12-28T08:00:00.105Z " + lines[1],
			"2026-12-28T08:00:00.106Z abcd",
			"2026-12-28T08:00:00.107Z =AbC1",
			"2026-12-28T08:00:00.108Z " + pemLine("END", "PGP PRIVATE KEY BLOCK"),
		}, "\n")
		assert.Equal(t, "2026-12-28T08:00:00.101Z [redacted private key block]", Redact(tsPGP))
	})

	t.Run("prefixed placeholders and prose stay unmasked", func(t *testing.T) {
		t.Parallel()
		for _, text := range []string{
			prefixLines("web-1  | ", []string{
				pemLine("BEGIN", "PRIVATE KEY"),
				"MIGTAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBHkwdwIBAQQg...",
				"(2-3 lines of base64)",
				pemLine("END", "PRIVATE KEY"),
			}),
			prefixLines("web-1  | ", []string{
				pemLine("BEGIN", "PRIVATE KEY"),
				"Put your private key here when deploying the service",
				"Then restart the container so it picks up the new config",
				pemLine("END", "PRIVATE KEY"),
			}),
			prefixLines("web-1  | ", []string{
				pemLine("BEGIN", "PUBLIC KEY"),
				lines[0],
				lines[1],
				pemLine("END", "PUBLIC KEY"),
			}),
			// Indented short unprefixed placeholder stays below the 48-byte floor.
			"  " + pemLine("BEGIN", "PRIVATE KEY") + "\n  MIIEvQIBADANBgkqhkiG9w0B\n",
		} {
			assert.Equal(t, text, Redact(text))
			assert.Empty(t, Scan(text))
		}
	})
}

func TestANSIColoredSecretsDetectedAndMasked(t *testing.T) {
	t.Parallel()
	const awsKey = "AKIA" + "7QHWN2DKR4FYPLJM"
	const ghPat = "ghp_" + "8Hk3Wn7Dz4Rp2Vx9Mb6Tj0Qc5Lm1Yp8Bv4Hg"
	secret40 := fakeSecret(420, 40, testAlnum)
	vaultToken := "hvs." + fakeSecret(421, 90, testAlnum)
	lines := fakeKeyLines(2)

	t.Run("colored vendor tokens", func(t *testing.T) {
		t.Parallel()
		in := "key \x1b[31m" + awsKey + "\x1b[0m and \x1b[1;32m" + ghPat + "\x1b[0m"
		got := Scan(in)
		require.Len(t, got, 2)
		assert.Equal(t, awsKey, in[got[0].Start:got[0].End])
		assert.Equal(t, ghPat, in[got[1].Start:got[1].End])
		assert.Len(t, ScanDefinite(in), 2)

		val, ok := Verify(got[0].Rule, "message", in, got[0].Start, got[0].End)
		assert.True(t, ok)
		assert.Equal(t, awsKey, val)

		want := "key \x1b[31mAKIA…PLJM\x1b[0m and \x1b[1;32mghp_…v4Hg\x1b[0m"
		assert.Equal(t, want, Redact(in))

		raw, err := json.Marshal(map[string]string{"out": in})
		require.NoError(t, err)
		maskedJSON := RedactJSON(string(raw))
		assert.NotContains(t, maskedJSON, awsKey)
		assert.NotContains(t, maskedJSON, ghPat)
		assert.Contains(t, maskedJSON, "AKIA…PLJM")
		assert.Contains(t, maskedJSON, "ghp_…v4Hg")
	})

	t.Run("colored assignment and CLI flag", func(t *testing.T) {
		t.Parallel()
		in := "export \x1b[36mVAULT_TOKEN\x1b[0m=\x1b[32m" + vaultToken + "\x1b[0m"
		assert.Equal(t, "export \x1b[36mVAULT_TOKEN\x1b[0m=\x1b[32m…"+vaultToken[len(vaultToken)-4:]+"\x1b[0m", Redact(in))
		require.Len(t, Scan(in), 1)

		cli := "deploy --token \x1b[33m" + secret40 + "\x1b[0m"
		assert.Equal(t, "deploy --token \x1b[33m…"+secret40[len(secret40)-4:]+"\x1b[0m", Redact(cli))
		require.Len(t, Scan(cli), 1)
	})

	t.Run("colored docker compose private key", func(t *testing.T) {
		t.Parallel()
		in := strings.Join([]string{
			"\x1b[36mweb-1  |\x1b[0m " + pemLine("BEGIN", "PRIVATE KEY"),
			"\x1b[36mweb-1  |\x1b[0m " + lines[0],
			"\x1b[36mweb-1  |\x1b[0m " + lines[1],
			"\x1b[36mweb-1  |\x1b[0m " + pemLine("END", "PRIVATE KEY"),
		}, "\n")
		assert.Equal(t, "\x1b[36mweb-1  |\x1b[0m [redacted private key block]", Redact(in))
		require.Len(t, ScanDefinite(in), 1)
	})

	t.Run("colored benign digest stays unmasked", func(t *testing.T) {
		t.Parallel()
		digest := fakeSecret(422, 64, "0123456789abcdef")
		in := "sha256:\x1b[32m" + digest + "\x1b[0m"
		assert.Equal(t, in, Redact(in))
	})

	t.Run("color change inside token detected and masked", func(t *testing.T) {
		t.Parallel()
		split := "tok \x1b[31m" + ghPat[:4] + "\x1b[0m" + ghPat[4:] + " end"
		got := Scan(split)
		require.Len(t, got, 1)
		assert.Equal(t, "github-pat", got[0].Rule)
		assert.Len(t, ScanDefinite(split), 1)
		val, ok := Verify(got[0].Rule, "message", split, got[0].Start, got[0].End)
		assert.True(t, ok)
		assert.Equal(t, ghPat, val)
		assert.Equal(t, "tok \x1b[31mghp_…v4Hg end", Redact(split))

		// When the prefix before a mid-token color change already satisfies the
		// rule's minimum length, ScanDefinite must still report only one finding.
		glPat := "glpat-" + fakeSecret(423, 28, testAlnum)
		glSplit := glPat[:26] + "\x1b[31m" + glPat[26:] + "\x1b[0m"
		require.Len(t, ScanDefinite(glSplit), 1)
		assert.Equal(t, "glpat-…"+glPat[len(glPat)-4:]+"\x1b[0m", Redact(glSplit))

		oaiKey := "sk-proj-" + fakeSecret(424, 48, testAlnum)
		oaiSplit := oaiKey[:32] + "\x1b[31m" + oaiKey[32:] + "\x1b[0m"
		require.Len(t, ScanDefinite(oaiSplit), 1)
		assert.Equal(t, "sk-proj-…"+oaiKey[len(oaiKey)-4:]+"\x1b[0m", Redact(oaiSplit))
	})

	t.Run("JSON-escaped ANSI colors masked in RedactWindow", func(t *testing.T) {
		t.Parallel()
		rawWrap := `{"output":"\u001b[31m` + ghPat + `\u001b[0m","api_key":"\u001b[32m` + secret40 + `\u001b[0m"}`
		win := RedactWindow(rawWrap, 0, len(rawWrap))
		assert.NotContains(t, win, ghPat)
		assert.NotContains(t, win, secret40)
		assert.Contains(t, win, "ghp_…v4Hg")
		assert.Contains(t, win, "…"+secret40[len(secret40)-4:])

		rawMid := `{"output":"prefix\n\u001b[31m` + ghPat[:4] + `\u001b[0m` + ghPat[4:] + `\u001b[0m"}`
		winMid := RedactWindow(rawMid, 0, len(rawMid))
		assert.NotContains(t, winMid, ghPat[4:])
		assert.Contains(t, winMid, "ghp_…v4Hg")
	})

	t.Run("unrelated ANSI code preserves rule precedence on identical spans", func(t *testing.T) {
		t.Parallel()
		// jwt precedes high-entropy-assignment in rules; an unrelated ANSI
		// reset elsewhere in the text must not flip the mask from "eyJ…" to "…xxxx".
		jwt := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkFsaWNlIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
		plain := "TOKEN=" + jwt
		withANSI := "\x1b[0m" + plain
		assert.Equal(t, "\x1b[0m"+Redact(plain), Redact(withANSI))
		assert.Contains(t, Redact(withANSI), "eyJ…")
	})

	t.Run("unfinished prefixed private keys ending before closing JSON punctuation", func(t *testing.T) {
		t.Parallel()
		body1 := fakeSecret(430, 64, testBase64)
		body2 := fakeSecret(431, 48, testBase64)
		single := `{"output":"web-1  | -----BEGIN PRIVATE KEY-----\nweb-1  | ` + body1 + `"}`
		assert.Equal(t, `{"output":"web-1  | [redacted private key block]"}`, Redact(single))
		assert.Equal(t, `{"output":"web-1  | [redacted private key block]"}`, RedactWindow(single, 0, len(single)))

		multi := `{"output":"\nweb-1  | -----BEGIN PRIVATE KEY-----\nweb-1  | ` + body1 + `\nweb-1  | ` + body2 + `","next":"ok"}`
		wantMulti := `{"output":"\nweb-1  | [redacted private key block]","next":"ok"}`
		assert.Equal(t, wantMulti, Redact(multi))
		assert.Equal(t, wantMulti, RedactWindow(multi, 0, len(multi)))
	})
}
