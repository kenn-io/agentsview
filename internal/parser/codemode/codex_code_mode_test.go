package codemode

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
		{
			"batch in order",
			`await Promise.all([tools.exec_command({cmd: "a"}), tools.exec_command({"cmd": 'b', workdir: dir})]);`,
			[]string{"a", "b"},
		},
		{
			"literal workdir",
			`await tools.exec_command({cmd: "make", workdir: "/repo/lib"}); await tools.exec_command({cmd: "ls"});`,
			[]string{"make\n# workdir: /repo/lib", "ls"},
		},
		{"const command and patch", patch + `const c = "make";
await tools.exec_command({cmd: c}); await tools.apply_patch(patch);`, []string{"make"}},
		{"patch object", `await tools.exec_command({cmd: "a"}); await tools.apply_patch({patch: "*** Begin Patch"});`, []string{"a"}},
		{"runtime-built command", `await tools.exec_command({cmd: "gh pr view " + n});`, nil},
		{"runtime-built patch", `await tools.exec_command({cmd: "a"}); await tools.apply_patch(build());`, nil},
		{"under if", `if (ok) { await tools.exec_command({cmd: "a"}); }`, nil},
		{"under loop", `for (const n of list) await tools.exec_command({cmd: "a"});`, nil},
		{"under do loop", `do { await tools.exec_command({cmd: "a"}); } while (more());`, nil},
		{"under try", `try { await tools.exec_command({cmd: "a"}); } catch {}`, nil},
		{"under function", `async function run() { await tools.exec_command({cmd: "a"}); }`, nil},
		{"object default", `const {r = await tools.exec_command({cmd: "git status"})} = {r: 1};`, nil},
		{"array default", `const [r = await tools.exec_command({cmd: "git status"})] = list;`, nil},
		{"assignment default", `({r = await tools.exec_command({cmd: "git status"})} = {r: 1});`, nil},
		{"destructured command", `const {output} = await tools.exec_command({cmd: "a"});`, []string{"a"}},
		{"under arrow", `const run = () => tools.exec_command({cmd: "a"});`, nil},
		{"under ternary", `ok ? await tools.exec_command({cmd: "a"}) : null;`, nil},
		{"under and", `ok && await tools.exec_command({cmd: "a"});`, nil},
		{"under or", `ok || await tools.exec_command({cmd: "a"});`, nil},
		{"under nullish", `ok ?? await tools.exec_command({cmd: "a"});`, nil},
		{"after exit", `if (r.exit_code) exit(); await tools.exec_command({cmd: "git push"});`, nil},
		{"after throw", `if (r.exit_code) throw r; await tools.exec_command({cmd: "git push"});`, nil},
		{"after return", `if (r.exit_code) return; await tools.exec_command({cmd: "git push"});`, nil},
		{"after break", `gate: { if (r.exit_code) break gate; await tools.exec_command({cmd: "git push"}); }`, nil},
		{"exit after command", `await tools.exec_command({cmd: "a"}); exit();`, []string{"a"}},
		{"returned command", `return await tools.exec_command({cmd: "a"});`, []string{"a"}},
		{"arrow before command", `const out = list.map(r => r.output); await tools.exec_command({cmd: "a"});`, []string{"a"}},
		{"surrogate pair", `await tools.exec_command({cmd: "cat \uD83D\uDE00.go"});`, []string{"cat \U0001F600.go"}},
		{"aliased tools", `const t = tools; await t.exec_command({cmd: "npm test"}); await tools.exec_command({cmd: "git status"});`, nil},
		{"other tool", `await tools.exec_command({cmd: "a"}); await tools.write_stdin({session_id: 1});`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, CodeModeCommands(tc.script))
		})
	}
}

func TestCodeModeArgumentName(t *testing.T) {
	calls := CodeModeCalls(`const api_key = "example"; tools.apply_patch(api_key); tools.apply_patch("example")`)
	if assert.Len(t, calls, 2) {
		assert.Equal(t, "api_key", calls[0].ArgName)
		assert.Empty(t, calls[1].ArgName)
	}
}
