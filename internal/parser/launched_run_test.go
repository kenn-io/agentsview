package parser

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestLaunchedRunID(t *testing.T) {
	banner := testkit.CodexBannerFor(testkit.LaunchedID)
	thread := `{"type":"thread.started","thread_id":"` + testkit.LaunchedID + `"}`
	result := `{"type":"result","session_id":"` + testkit.LaunchedID + `"}`
	tests := []struct {
		name, input, output, want string
	}{
		{"codex banner", "codex exec hello", banner, "codex:" + testkit.LaunchedID},
		{"codex banner in exec_command output", `{"cmd":"codex exec hello"}`, "Chunk ID: abc\nWall time: 1 seconds\nProcess exited with code 0\nOutput:\n" + banner, "codex:" + testkit.LaunchedID},
		{"codex banner with CRLF", "codex exec hello", strings.ReplaceAll(banner, "\n", "\r\n"), "codex:" + testkit.LaunchedID},
		{"codex thread.started", "codex exec --json hello", "Output:\n" + thread + "\n" + `{"type":"turn.started"}`, "codex:" + testkit.LaunchedID},
		{"codex wrapped in env and bash -c", "env X=1 bash -lc 'codex.exe exec --json hello'", thread, "codex:" + testkit.LaunchedID},
		{"codex argv input", `{"command":["codex","exec","hello"]}`, banner, "codex:" + testkit.LaunchedID},
		{"loose session id line is not a banner", "codex exec hello", "session id: " + testkit.LaunchedID, ""},
		{"claude --session-id", `{"command":"claude -p --session-id ` + testkit.LaunchedID + ` hello"}`, "", testkit.LaunchedID},
		{"claude --session-id=", "claude --session-id=" + testkit.LaunchedID + " -p hello", "", testkit.LaunchedID},
		{"claude Windows path", `'C:\Program Files\claude.exe' -p --session-id ` + testkit.LaunchedID, "", testkit.LaunchedID},
		{"claude option value is not the flag", "claude -p --model --session-id " + testkit.LaunchedID, "", ""},
		{"claude JSON result", "claude -p --output-format json hello", result, testkit.LaunchedID},
		{"claude flag and matching output", "claude -p --output-format json --session-id " + testkit.LaunchedID, result, testkit.LaunchedID},
		{"conflicting claude IDs", "claude -p --output-format json --session-id " + testkit.LaunchedOther, result, ""},
		{"conflicting codex banners", "codex exec hello", banner + testkit.CodexBannerFor(testkit.LaunchedOther), ""},
		{"two launches", "codex exec a; codex exec b", banner, ""},
		{"other agent's evidence", "codex exec hello", result, ""},
		{"ID in a call that starts no run", "grep 'session id' ~/.codex/log.txt", banner, ""},
		{"quoted launcher text", "echo 'codex exec hello'", banner, ""},
		{"launch inside a launcher's argument", `codex exec "$(claude -p --session-id ` + testkit.LaunchedOther + ` x)"`, banner, ""},
		{"quoted launcher in an argument stays text", `codex exec 'claude -p --session-id ` + testkit.LaunchedOther + `'`, banner, "codex:" + testkit.LaunchedID},
		{"interactive session", "claude --session-id " + testkit.LaunchedID, "", ""},
		{"codex exec resume", "codex exec resume " + testkit.LaunchedID, banner, ""},
		{"codex exec resume with options", "codex exec --json resume --last", thread, ""},
		{"codex resume after --color value", "codex exec --color never resume --last", banner, ""},
		{"codex resume after --thread-source value", "codex exec --thread-source cli resume " + testkit.LaunchedID, banner, ""},
		{"codex prompt mentioning resume", "codex exec 'resume the review'", banner, "codex:" + testkit.LaunchedID},
		{"claude -r", "claude -p --output-format json -r " + testkit.LaunchedID, result, ""},
		{"claude --resume", "claude --resume=" + testkit.LaunchedID + " -p --output-format json", result, ""},
		{"claude --continue", "claude -p --continue --output-format json", result, ""},
		{"claude -c", "claude -c -p --session-id " + testkit.LaunchedID, "", ""},
		{"codex exec alias", "codex e x", banner, "codex:" + testkit.LaunchedID},
		{"codex option before exec", "codex -m model exec hello", banner, "codex:" + testkit.LaunchedID},
		{"claude option before print", "claude --model opus -p --session-id " + testkit.LaunchedID, "", testkit.LaunchedID},
		{"codex directory named exec", "codex -C exec", banner, ""},
		{"claude prompt flag value", "claude --append-system-prompt -p --session-id " + testkit.LaunchedID, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, LaunchedRunID(tt.input, tt.output))
		})
	}
}
