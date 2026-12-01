package friction

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCodexTextErrorKey(t *testing.T) {
	const body = "permission denied"
	key := ErrorKey("exec_command", body)
	for _, duration := range []string{"0.42", "1.23"} {
		assert.Equal(t, key, ErrorKey("exec_command", "Exit code: 1\nWall time: "+duration+" seconds\nOutput:\n"+body))
		assert.Equal(t, key, ErrorKey("exec_command", "Chunk ID: a\nWall time: "+duration+" seconds\nProcess exited with code 1\nFinal output:\n"+body))
	}
	assert.NotEqual(t, key, ErrorKey("exec_command", `{"output":"permission denied","metadata":{},"status":"ok"}`))
	assert.NotEmpty(t, ErrorKey("exec_command", `{"output":" ","metadata":{"exit_code":1}}`))
}

func TestErrorKeyKeepsBusinessMetadata(t *testing.T) {
	const body = "operation failed"
	const quota = `{"output":"operation failed","metadata":{"error_code":"quota_exhausted"}}`
	const disabled = `{"output":"operation failed","metadata":{"error_code":"account_disabled"}}`
	const quotaExit = `{"output":"request failed","metadata":{"exit_code":1,"code":"quota_exhausted"}}`
	const disabledExit = `{"output":"request failed","metadata":{"exit_code":1,"code":"account_disabled"}}`
	assert.NotEqual(t, ErrorKeyPrefix(quotaExit), ErrorKeyPrefix(disabledExit))
	const quotaDur = `{"output":"request failed","metadata":{"exit_code":1,"duration_seconds":{"code":"quota_exhausted"}}}`
	const disabledDur = `{"output":"request failed","metadata":{"exit_code":1,"duration_seconds":{"code":"account_disabled"}}}`
	assert.NotEqual(t, ErrorKeyPrefix(quotaDur), ErrorKeyPrefix(disabledDur))
	assert.NotEqual(t, ErrorKeyPrefix(quota), ErrorKeyPrefix(disabled))
	for _, result := range []string{
		quota, disabled,
		`{"output":"operation failed","metadata":{"exit_code":null}}`,
		`{"output":"operation failed","metadata":{"exit_code":"pending"}}`,
	} {
		assert.NotEqual(t, ErrorKeyPrefix(body), ErrorKeyPrefix(result))
	}
}

func TestErrorKeyKeepsPlainTextBlocks(t *testing.T) {
	// A tool can return an array of business records rather than an exec result.
	const two = `[{"type":"text","text":"first"},{"type":"text","text":"second"}]`
	const one = `[{"type":"text","text":"first second"}]`
	assert.NotEqual(t, ErrorKey("Bash", one), ErrorKey("Bash", two))
	assert.NotEqual(t, ErrorKeyPrefix(one), ErrorKeyPrefix("first second"))
}

func TestErrorKey(t *testing.T) {
	for _, tc := range []struct{ name, a, b, different string }{
		{"rust", "error[E0277]: bad type\n --> /tmp/src.rs:10:1", "E0277", "E0599"},
		{"typescript", "index.ts(5,1): error TS2322: cannot assign", "TS2322", "TS2304"},
		{"eslint", "/tmp/src.js\n  1:3  error  Unexpected console  no-console", "  12:3  warning  Console call  no-console", "  1:3  error  Unexpected alert  no-alert"},
		{"go", "--- FAIL: TestFoo/Sub (0.1s)\n exit status 1", "--- FAIL: TestFoo/Sub (0.7s)", "--- FAIL: TestFoo/Other (0.7s)"},
		{"pytest", "FAILED /tmp/a/test_x.py::test_name[1] - failed", "FAILED /other/checkout/test_x.py::test_name[1] - changed", "FAILED tests/test_x.py::test_name[2] - failed"},
		{"vitest", "FAIL  src/math.test.ts > math > adds\nAssertionError: A", " FAIL src/math.test.ts > math > adds\nAssertionError: B", "FAIL src/math.test.ts > math > subtracts"},
		{"jest", "FAIL src/math.test.ts\n  ● math › adds\n    Expected: 2", "FAIL src/math.test.ts\n  ● math › adds\n    Expected: 3", "FAIL src/math.test.ts\n  ● math › subtracts"},
		{"noise", "2026-11-28T12:34:56.123Z failed at /tmp/one/main.go:123:45\n address 0xFF line 123 after 12.3ms", `2025-02-03 01:02:03,123 failed at C:\Temp\two\main.go:345:1 address 0xBEEF line 5 after 1m20s`, "2025-02-03 01:02:03,123 failed at /tmp/new.go:3:2 address 0xAA line 6 after 4.5s: permission denied"},
		{"quoted absolute paths", `could not read "C:\Program Files\test\main.c"`, `could not read "/tmp/spaced folder/main.c"`, `could not write "/tmp/spaced folder/main.c"`},
		{"color", "\x1b[31merror[E0277]\x1b[0m: bad type", "E0277", "E0599"},
		{"go subtest", "--- FAIL: TestFoo (0.2s)\n    --- FAIL: TestFoo/Add (0.1s)\n    --- FAIL: TestFoo/Sub (0.1s)", "--- FAIL: TestFoo/Add", "--- FAIL: TestFoo/Sub"},
		{"adjacent URL and location", "https://svc/p),/a/src.go:12", "https://svc/p),/b/src.go:54", "https://svc/q),/b/src.go:54"},
		{"URL query punctuation", "https://svc?q=(x),/first", "https://svc?q=(x),/first", "https://svc?q=(x),/second"},
		{"URL port", "dial https://svc:443/api", "dial https://svc:443/api", "dial https://svc:8443/api"},
		{"URL query", "GET https://svc?q=/first", "GET https://svc?q=/first", "GET https://svc?q=/second"},
		{"system error code", "error 0x80070005", "error 0x80070005", "error 0x80004005"},
		{"keep URLs", "could not reach https://first.example/api", "could not reach https://first.example/api", "could not reach https://second.example/api"},
		{"keep relative paths", "could not read src/main.go", "could not read src/main.go", "could not read lib/main.go"},
		{"source position", "src/main.go:12:3: unexpected token", "src/main.go:84:9: unexpected token", "src/other.go:12:3: unexpected token"},
		{"source line", "main.py:12", "main.py:39", "other.py:12"},
		{"status code", "request failed (status:401) after 12ms", "request failed (status:401) after 75ms", "request failed (status:503) after 12ms"},
		{"numeric image tag", "manifest for postgres:91 not found", "manifest for postgres:91 not found", "manifest for postgres:92 not found"},
		{"dotted image tag", "manifest for registry.example/team.db:91 not found", "manifest for registry.example/team.db:91 not found", "manifest for registry.example/team.db:92 not found"},
		{"registry port", "dial registry.example:5000 failed", "dial registry.example:5000 failed", "dial registry.example:5001 failed"},
		{"alphanumeric image tag", "manifest for team.go:91-alpine not found", "manifest for team.go:91-alpine not found", "manifest for team.go:92-alpine not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := ErrorKey("Bash", tc.a)
			assert.Regexp(t, `^ek1:`, key)
			assert.Equal(t, key, ErrorKey("Bash", tc.b))
			assert.NotEqual(t, key, ErrorKey("Bash", tc.different))
			assert.NotEqual(t, key, ErrorKey("Edit", tc.a))
		})
	}
	assert.Empty(t, ErrorKey("Bash", " \n\t "))
}

func TestErrorKeyAdjacentLinks(t *testing.T) {
	const prefix = "[primary](https://svc/p),[secondary](https://api"
	assert.NotEqual(t, ErrorKeyPrefix(prefix+":443/x)"), ErrorKeyPrefix(prefix+":8443/x)"))
	assert.NotEqual(t, ErrorKeyPrefix(prefix+"?q=/first)"), ErrorKeyPrefix(prefix+"?q=/second)"))
}

func TestErrorFingerprintUnchanged(t *testing.T) {
	sig := DetectErrors([]Message{failedTool("Bash", "error[E0277]: bad type")}, "session")[0]
	assert.Equal(t, "[friction/error] Bash: error[E0277]: bad type", sig.Title())
	assert.Equal(t, "fl1:bf86262cdcfafd37e5563c79af707257cd9118d178cd0c672ad41c5cd6d1f634", sig.Fingerprint())
}
