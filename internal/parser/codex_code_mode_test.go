package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCodeModeCommands(t *testing.T) {
	const patch = `const patch = "*** Begin Patch\n*** Add File: a.go\n+x\n*** End Patch";` + "\n"
	for _, tc := range []struct {
		name   string
		script string
		want   []string
	}{
		{"single", `const r = await tools.exec_command({cmd: "go test ./..."}); text(r.output);`, []string{"go test ./..."}},
		{
			"batch in order",
			`await Promise.all([tools.exec_command({cmd: "a"}), tools.exec_command({"cmd": 'b', workdir: dir})]);`,
			[]string{"a", "b"},
		},
		{"const command and patch", patch + `const c = "make";
await tools.exec_command({cmd: c}); await tools.apply_patch(patch);`, []string{"make"}},
		{"patch object", `await tools.exec_command({cmd: "a"}); await tools.apply_patch({patch: "*** Begin Patch"});`, []string{"a"}},
		{"patch only", patch + `await tools.apply_patch(patch);`, nil},
		{"runtime-built command", `await tools.exec_command({cmd: "gh pr view " + n});`, nil},
		{"template substitution", "await tools.exec_command({cmd: `gh pr view ${n}`});", nil},
		{"runtime-built patch", `await tools.exec_command({cmd: "a"}); await tools.apply_patch(build());`, nil},
		{"under if", `if (ok) { await tools.exec_command({cmd: "a"}); }`, nil},
		{"under loop", `for (const n of list) await tools.exec_command({cmd: "a"});`, nil},
		{"under do loop", `do { await tools.exec_command({cmd: "a"}); } while (more());`, nil},
		{"under try", `try { await tools.exec_command({cmd: "a"}); } catch {}`, nil},
		{"under function", `async function run() { await tools.exec_command({cmd: "a"}); }`, nil},
		{"under arrow", `const run = () => tools.exec_command({cmd: "a"});`, nil},
		{"under ternary", `ok ? await tools.exec_command({cmd: "a"}) : null;`, nil},
		{"under and", `ok && await tools.exec_command({cmd: "a"});`, nil},
		{"under or", `ok || await tools.exec_command({cmd: "a"});`, nil},
		{"under nullish", `ok ?? await tools.exec_command({cmd: "a"});`, nil},
		{"under with", `await tools.exec_command({cmd: "a"}); with (o) { tools.exec_command({cmd: "b"}); }`, nil},
		{"after exit", `if (r.exit_code) exit(); await tools.exec_command({cmd: "git push"});`, nil},
		{"after throw", `if (r.exit_code) throw r; await tools.exec_command({cmd: "git push"});`, nil},
		{"after return", `if (r.exit_code) return; await tools.exec_command({cmd: "git push"});`, nil},
		{"after break", `gate: { if (r.exit_code) break gate; await tools.exec_command({cmd: "git push"}); }`, nil},
		{"after unguarded break", `gate: { break gate; } await tools.exec_command({cmd: "git push"});`, nil},
		{"exit after command", `await tools.exec_command({cmd: "a"}); exit();`, []string{"a"}},
		{"returned command", `return await tools.exec_command({cmd: "a"});`, []string{"a"}},
		{"arrow before command", `const out = list.map(r => r.output); await tools.exec_command({cmd: "a"});`, []string{"a"}},
		{"surrogate pair", `await tools.exec_command({cmd: "cat \uD83D\uDE00.go"});`, []string{"cat \U0001F600.go"}},
		{"lone surrogate", `await tools.exec_command({cmd: "a\uD83D"});`, []string{"a\uFFFD"}},
		{"other tool", `await tools.exec_command({cmd: "a"}); await tools.write_stdin({session_id: 1});`, nil},
		{"aliased tool", `await tools.exec_command({cmd: "a"}); const w = tools.write_stdin; await w({session_id: 1});`, nil},
		{"spread after command", `await tools.exec_command({cmd: "a", ...options});`, nil},
		{"no tools", `text("tools")`, nil},
		{"parse error", `await tools.exec_command({cmd: "a"`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, CodeModeCommands(tc.script))
		})
	}
}
