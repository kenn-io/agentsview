package friction

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestCodexMixedBlockErrorKey(t *testing.T) {
	const rust = `[{"type":"text","text":"log"},{"type":"output_text","text":"{\"output\":\"error[E0277]: bad type\",\"metadata\":{\"exit_code\":1,\"duration_seconds\":0.5}}"}]`
	assert.Equal(t, ErrorKeyPrefix("E0277"), ErrorKeyPrefix(rust))

	const split = `[{"type":"text","text":"log"},{"type":"text","text":"{\"output\":\"permission "},{"type":"output_text","text":"denied\",\"metadata\":{\"exit_code\":1}}"}]`
	assert.Equal(t, ErrorKeyPrefix("log\npermission denied"), ErrorKeyPrefix(split))
}

func TestCodexSplitExitHeaderErrorKey(t *testing.T) {
	const header = `Exit code: 1\nWall time: 1 second\nOutput:\n`
	want := ErrorKeyPrefix("command not found")
	require.Equal(t, want, ErrorKeyPrefix("Exit code: 1\nWall time: 1 second\nOutput:\ncommand not found"))
	for _, tc := range []struct{ name, text string }{
		{"header block then body", `[{"type":"output_text","text":"` + header + `"},{"type":"output_text","text":"command not found"}]`},
		{"header split across blocks", `[{"type":"output_text","text":"Exit code: 1\n"},{"type":"output_text","text":"Wall time: 1 second\nOutput:\ncommand not found"}]`},
		{"body split across blocks", `[{"type":"output_text","text":"` + header + `command "},{"type":"output_text","text":"not found"}]`},
		{"chunk header", `[{"type":"output_text","text":"Chunk ID: c1\nWall time: 1 second\nProcess exited with code 1\nOutput:\n"},{"type":"output_text","text":"command not found"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, want, ErrorKeyPrefix(tc.text))
		})
	}
	// Stdout after the header is not another envelope to unwrap.
	const stdoutJSON = `[{"type":"output_text","text":"` + header + `"},{"type":"output_text","text":"{\"output\":\"permission denied\",\"metadata\":{\"exit_code\":1}}"}]`
	assert.NotEqual(t, ErrorKeyPrefix("permission denied"), ErrorKeyPrefix(stdoutJSON))
	// A header with no body keeps the whole text, like the string form.
	const empty = `[{"type":"output_text","text":"Exit code: 1\n"},{"type":"output_text","text":"Wall time: 1 second\nOutput:\n"}]`
	assert.NotEmpty(t, ErrorKeyPrefix(empty))
	// An image ends the run, so a header before it does not own later text.
	const image = `[{"type":"output_text","text":"` + header + `"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"output_text","text":"command not found"}]`
	assert.NotEqual(t, want, ErrorKeyPrefix(image))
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
	assert.Equal(t, ErrorKeyPrefix("permission denied"), ErrorKeyPrefix(`[{"type":"text","text":"{\"output\":\"permission denied\",\"metadata\":{\"exit_code\":1}}"}]`))
	assert.Equal(t, ErrorKeyPrefix("permission denied"), ErrorKeyPrefix(`[{"type":"output_text","text":"Exit code: 1\nWall time: 0.1 seconds\nOutput:\npermission denied"}]`))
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
