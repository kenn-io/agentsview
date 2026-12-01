package sync

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func checkProviderRepair(t *testing.T, e *Engine, d *db.DB, id string, fail int, repair *int) string {
	t.Helper()
	ctx := t.Context()
	require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
	require.NoError(t, d.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{RulesVersion: "friction-v3"}}))
	_, err := e.BackfillFriction(ctx)
	require.NoError(t, err)
	session, err := d.GetSessionFull(ctx, id)
	require.NoError(t, err)
	require.Equal(t, friction.RulesVersion, session.FrictionRulesVersion)
	return checkRepairFinding(t, d, id, fail, repair)
}

func checkRepairFinding(t *testing.T, d *db.DB, id string, fail int, repair *int) string {
	t.Helper()
	findings, err := d.SessionFrictionFindings(t.Context(), id)
	require.NoError(t, err)
	for _, f := range findings {
		if f.Kind == "error" && f.MessageOrdinal != nil && *f.MessageOrdinal == fail {
			if repair == nil {
				require.Nil(t, f.RepairOrdinal)
			} else {
				require.NotNil(t, f.RepairOrdinal)
				require.Equal(t, *repair, *f.RepairOrdinal)
			}
			return f.ErrorKey
		}
	}
	require.FailNowf(t, "missing error finding", "ordinal %d", fail)
	return ""
}

func writeClaudeRetry(t *testing.T, dir, tool, content string) string {
	t.Helper()
	args := map[string]string{"command": "build"}
	if tool == "Read" {
		args = map[string]string{"file_path": "errors.txt"}
	}
	call := func(id, ts string) string {
		return testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "tool_use", "name": tool, "id": id, "input": args}}, ts)
	}
	return writeFrictionClaudeSession(t, dir, "retry", call("a", "2026-09-16T01:00:04Z"),
		`{"type":"user","timestamp":"2026-09-16T01:00:05Z","message":{"content":[{"type":"tool_result","tool_use_id":"a","is_error":true,"content":"missing file"}]}}`,
		call("b", "2026-09-16T01:00:06Z"), `{"type":"user","timestamp":"2026-09-16T01:00:07Z","message":{"content":[{"type":"tool_result","tool_use_id":"b"`+content+`}]}}`)
}

func TestClaudeRepairPayload(t *testing.T) {
	for _, tc := range []struct {
		name, tool, content string
		want                *int
	}{
		{"file contents", "Read", `,"content":"error: this is a line of the requested file"`, new(6)},
		{"missing result", "Bash", "", nil},
		{"empty blocks", "Bash", `,"content":[]`, new(6)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFrictionFixture(t)
			writeClaudeRetry(t, fx.claudeDir, tc.tool, tc.content)
			checkProviderRepair(t, fx.engine, fx.db, "retry", 4, tc.want)
		})
	}
}

func TestClaudeArchivedFrictionRetry(t *testing.T) {
	for _, tc := range []struct {
		name, content, status string
		version               int
		upgrade               bool
		repair                *int
	}{
		{"legacy empty", `,"content":""`, "", 197, false, nil},
		{"unversioned empty", `,"content":""`, "", 0, false, nil},
		{"legacy output", `,"content":"ok"`, "", 197, false, new(6)},
		{"legacy completed", `,"content":""`, "completed", 197, false, new(6)},
		{"reparse silent completion", `,"content":""`, "", 197, true, nil},
		{"reparse missing", "", "", 197, true, nil},
		{"reparse null", `,"content":null`, "", 197, true, nil},
		{"current missing", "", "unknown", 198, false, nil},
		{"current null", `,"content":null`, "unknown", 198, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fx := newFrictionFixture(t)
			path := writeClaudeRetry(t, fx.claudeDir, "Bash", tc.content)
			require.Equal(t, 1, fx.engine.SyncAll(ctx, nil).Synced)
			if !tc.upgrade {
				require.NoError(t, os.Remove(path))
			}
			const retryEvent = " WHERE session_id = 'retry' AND tool_call_message_ordinal = 6"
			if tc.status == "completed" || tc.upgrade {
				// Model the stored event, not the output of today's parser:
				// v197 stored the same blank status for silent and absent results.
				require.NoError(t, fx.db.Update(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, "UPDATE tool_result_events SET status = ?"+retryEvent, tc.status)
					return err
				}))
			}
			var status string
			require.NoError(t, fx.db.Reader().QueryRow(ctx, "SELECT status FROM tool_result_events"+retryEvent).Scan(&status))
			require.Equal(t, tc.status, status)
			require.NoError(t, fx.db.SetSessionDataVersion(ctx, "retry", tc.version))
			require.NoError(t, fx.db.UpdateSessionSignals(ctx, "retry", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{RulesVersion: "friction-v3"}}))
			backfill := func(want *int) *db.Session {
				t.Helper()
				_, err := fx.engine.BackfillFriction(ctx)
				require.NoError(t, err)
				s, err := fx.db.GetSessionFull(ctx, "retry")
				require.NoError(t, err)
				require.NotNil(t, s)
				require.Equal(t, friction.RulesVersion, s.FrictionRulesVersion)
				key := checkRepairFinding(t, fx.db, "retry", 4, want)
				require.NotEmpty(t, key)
				result, err := fx.db.LookupFrictionErrors(ctx, db.FrictionLookupQuery{Text: "missing file"})
				require.NoError(t, err)
				require.Len(t, result.Patterns, 1)
				require.Equal(t, 1, result.Patterns[0].OccurrenceCount)
				if want == nil {
					require.Empty(t, result.Repairs)
				} else {
					require.Len(t, result.Repairs, 1)
					require.Equal(t, *want, result.Repairs[0].RepairOrdinal)
				}
				return s
			}
			old := backfill(tc.repair)
			require.Equal(t, tc.version, old.DataVersion)
			if tc.upgrade {
				require.Equal(t, 1, fx.engine.SyncAll(ctx, nil).Synced)
				var want *int
				if tc.content == `,"content":""` {
					want = new(6)
				}
				current := backfill(want)
				require.Equal(t, db.CurrentDataVersion(), current.DataVersion)
				if want != nil {
					require.NotNil(t, old.TranscriptRevision)
					require.Equal(t, old.TranscriptRevision, current.TranscriptRevision)
				} else {
					require.NoError(t, fx.db.Reader().QueryRow(ctx, "SELECT status FROM tool_result_events"+retryEvent).Scan(&status))
					require.Equal(t, "unknown", status)
				}
			}
		})
	}
}

func TestCodexExecRepair(t *testing.T) {
	block := func(s string) []map[string]string {
		return []map[string]string{{"type": "input_text", "text": s}}
	}
	for _, tc := range []struct {
		name   string
		middle any
		last   string
	}{
		{"exit metadata", `{"output":"","metadata":{"exit_code":1,"duration_seconds":0.2}}`, "success"},
		{"null envelope output", `{"output":null,"metadata":{"exit_code":1}}`, "ok"},
		{"missing envelope output", `{"metadata":{"exit_code":1}}`, "ok"},
		{"successful envelope", "exit status 1", `{"output":"command not found in sample log","metadata":{"exit_code":0}}`},
		{"empty output", "exit status 1", ""},
		{"null metadata", `{"metadata":null}`, ""},
		{"business metadata", `{"output":"request failed","metadata":{"code":"quota_exhausted"}}`, ""},
		{"business zero", `{"output":"request failed","metadata":{"exit_code":0,"code":"quota_exhausted"}}`, ""},
		{"business nonzero", `{"output":"request failed","metadata":{"exit_code":1,"code":"account_disabled"}}`, ""},
		{"running JSON block", block(`{"output":"building","session_id":17}`), ""},
		{"running text block", block("Process running with session ID 17"), ""},
		{"running script cell", "Script running with cell ID g1\nWall time 30 seconds", ""},
		{"running script cell block", block("Script running with cell ID g1"), ""},
		{"failed text block", block("FAIL example/build"), ""},
		{"truncated running object", `{"output":"building","session_id":17`, ""},
		{"truncated block array type first", `[{"type":"input_text","text":"Process running with session ID 17"}`, ""},
		{"truncated block array text first", `[{"text":"Process running with session ID 17","type":"input_text"}`, ""},
		{"duplicate session_id", `{"output":"building","session_id":17,"session_id":18}`, ""},
		{"business duration object", `{"output":"building","metadata":{"exit_code":0,"duration_seconds":{"code":"quota_exhausted"}}}`, ""},
		{"missing output", "missing field", ""},
		{"cancelled", "cancelled call", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, root := writeCodexRetry(t, tc.middle, tc.last)
			for _, agent := range parser.CodexFormatAgents() {
				t.Run(string(agent), func(t *testing.T) {
					d := openTestDB(t)
					e := NewEngine(t.Context(), d, EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", FrictionEnabled: true})
					t.Cleanup(e.Close)
					checkProviderRepair(t, e, d, string(agent)+":"+id, 1, new(3))
				})
			}
		})
	}
}

func TestTraeXFrictionRetryBlocks(t *testing.T) {
	blocks := func(parts ...string) []map[string]string {
		var out []map[string]string
		for _, part := range parts {
			out = append(out, map[string]string{"type": "output_text", "text": part})
		}
		return out
	}
	check := func(t *testing.T, agent parser.AgentType, repair *int, outputs ...any) string {
		t.Helper()
		id, root := writeCodexOutputs(t, outputs...)
		d := openTestDB(t)
		e := NewEngine(t.Context(), d, EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", FrictionEnabled: true})
		t.Cleanup(e.Close)
		return checkProviderRepair(t, e, d, string(agent)+":"+id, 1, repair)
	}
	for _, tc := range []struct {
		name  string
		parts []string
	}{
		{"failure after newline", []string{"command not found\n", "--- FAIL: TestExample"}},
		{"failure leading newline", []string{"command not found", "\n--- FAIL: TestExample"}},
		{"failure after spaces", []string{"command not found", "  \n--- FAIL: TestExample"}},
		{"failure with diagnostic", []string{"command not found\n--- FAIL: TestExample\n", `{"diagnostic":"build"}`}},
		{"failure with business output", []string{"command not found\n--- FAIL: TestExample\n", `{"output":"custom","status":"ok"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := check(t, parser.AgentTraeX, new(2), blocks(tc.parts...), "ok")
			require.Equal(t, friction.ErrorKey("exec_command", "--- FAIL: TestExample"), key)
		})
	}
	for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentTraeX} {
		t.Run(string(agent)+"/completed chunk retry", func(t *testing.T) {
			check(t, agent, new(2), "command not found",
				blocks("log", `{"chunk_id":"c1","output":"ok","metadata":{"exit_code":0}}`))
		})
		for _, tc := range []struct{ name, stdout string }{
			{"truncated kubectl object", `{"kind":"Pod","metadata":{"name":"x"`},
			{"javascript output expression", `{ "output": path.join(dir) }`},
		} {
			t.Run(string(agent)+"/"+tc.name+" finding", func(t *testing.T) {
				check(t, agent, new(2), blocks("command not found\n", tc.stdout), "ok")
			})
		}
		t.Run(string(agent)+"/failed chunk finding", func(t *testing.T) {
			check(t, agent, new(2),
				blocks("log", `{"chunk_id":"c1","output":"command not found","metadata":{"exit_code":1}}`), "ok")
		})
	}
	t.Run("custom output", func(t *testing.T) {
		check(t, parser.AgentTraeX, nil, customRetryOutput{"errored", "tool unavailable"},
			customRetryOutput{"", blocks(`{"sess`, `ion_id":1}`)})
		check(t, parser.AgentTraeX, new(2), customRetryOutput{"errored", "tool unavailable"}, customRetryOutput{"", "ok"})
	})
	for _, tc := range []struct {
		name  string
		retry any
		want  *int
	}{
		{"zero chunk missing output", blocks("log", `{"chunk_id":"c1","metadata":{"exit_code":0}}`), nil},
		{"silent retry", blocks("", " \n "), new(2)},
		{"missing output", "missing field", nil},
		{"null output", nil, nil},
		{"running envelope", blocks("log", `{"session_id":"s1","output":"running"}`), nil},
		{"split zero exit", blocks("Exit code: 0\n", "Wall time: 1 second\nOutput:\nFAIL sample"), new(2)},
		{"stdout session", blocks("Exit code: 0\nWall time: 1 second\nOutput:\n", `{"session_id":1}`), new(2)},
		{"stdout exit", blocks("Exit code: 0\nWall time: 1 second\nOutput:\n", `{"metadata":{"exit_code":1}}`), new(2)},
		{"nested business JSON", blocks("log", `{"sample":`, `{"session_id":"s1"}`, "}"), new(2)},
		{"split failure", blocks("log\n", "build fail", "ed"), nil},
		{"split object with tail", blocks(`{"sess`, `ion_id":1}`+"\ntail"), nil},
		{"split truncated object", blocks(`{"sess`, `ion_id":1`), nil},
		{"split process header", blocks("log", "Process run", "ning with session ID 1"), nil},
		{"split script header", blocks("log", "Script run", "ning with cell ID g1"), nil},
		{"split running envelope", blocks("log", `{"sess`, `ion_id":"s1"}`), nil},
		{"running header", blocks("log", "Script running with cell ID g1"), nil},
		{"nonzero exit", blocks("log\n", "Exit code: 1"), nil},
		{"failed summary", blocks("ok\n", "FAIL example/build"), nil},
		{"business JSON", blocks("log", `{"foo":"bar"}`), new(2)},
		{"failed chunk empty output", blocks("log", `{"chunk_id":"c1","output":"","metadata":{"exit_code":1}}`), nil},
		{"zero chunk quoting failure", blocks("log", `{"chunk_id":"c1","output":"command not found","metadata":{"exit_code":0}}`), new(2)},
		{"zero chunk quoting exit status", blocks("log", `{"chunk_id":"c1","output":"exit status 1","metadata":{"exit_code":0}}`), new(2)},
		{"zero exit with live session", blocks("log", `{"session_id":1,"output":"ok","metadata":{"exit_code":0}}`), nil},
		{"duplicate exit code", blocks("log", `{"chunk_id":"c1","output":"ok","metadata":{"exit_code":0,"exit_code":1}}`), nil},
		{"failed then completed chunk", blocks(`{"output":"","metadata":{"exit_code":1}}`, "\n", `{"output":"ok","metadata":{"exit_code":0}}`), nil},
		{"truncated envelope in metadata", blocks("log", `{"output":"","metadata":{"exit_code":1`), nil},
		{"truncated envelope after metadata", blocks("log", `{"output":"","metadata":{"exit_code":1}`), nil},
		{"duplicate exit code without handle", blocks("log", `{"output":"ok","metadata":{"exit_code":0,"exit_code":1}}`), nil},
		{"duplicate exit code reversed", blocks("log", `{"output":"ok","metadata":{"exit_code":1,"exit_code":0}}`), nil},
		{"business diagnostic object", blocks("log", `{"diagnostic":"build"}`), new(2)},
		{"business nested session", blocks("log", `{"sample":{"session_id":"s1"}}`), new(2)},
		{"business duplicate key", blocks("log", `{"diagnostic":"build","diagnostic":"test"}`), new(2)},
		{"truncated business object", blocks("log", `{"diagnostic":"build"`), new(2)},
		{"nonzero exit header after log", blocks("log\n", "Exit code: 1\nWall time: 1 second\nOutput:\nboom"), nil},
		{"zero exit header after log", blocks("log\n", "Exit code: 0\nWall time: 1 second\nOutput:\nexit status 1"), new(2)},
	} {
		// These providers archive native block arrays, preserving their boundaries.
		for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentAugureCode, parser.AgentInterpreter} {
			t.Run(string(agent)+"/"+tc.name, func(t *testing.T) {
				check(t, agent, tc.want, "command not found", tc.retry)
			})
		}
	}
	for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentTraeX} {
		for _, tc := range []struct {
			name, status string
			output       any
			want         *int
		}{
			{"completed running handle", "completed", blocks(`{"session_id":1}`), nil},
			{"completed failed chunk", "completed", blocks(`{"chunk_id":"c1","output":"","metadata":{"exit_code":1}}`), nil},
			{"completed zero chunk", "completed", blocks(`{"chunk_id":"c1","output":"exit status 1","metadata":{"exit_code":0}}`), new(2)},
			{"errored zero chunk", "errored", blocks(`{"chunk_id":"c1","output":"ok","metadata":{"exit_code":0}}`), nil},
		} {
			t.Run(string(agent)+"/custom "+tc.name, func(t *testing.T) {
				check(t, agent, tc.want, customRetryOutput{"errored", "tool unavailable"}, customRetryOutput{tc.status, tc.output})
			})
		}
	}
	t.Run("codex failure suffix", func(t *testing.T) {
		check(t, parser.AgentCodex, nil, "command not found", blocks("log", "build fail", "ed"))
	})
	t.Run("traex archive status and finding parity", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			outputs      []any
			wantStatuses [2]string
			wantRepair   *int
		}{
			{
				name:       "split failed empty envelope",
				outputs:    []any{blocks(`{"metadata":{"exit_code":1},`, `"output":""}`), "ok"},
				wantRepair: new(2),
			},
			{
				name:       "single failed empty envelope",
				outputs:    []any{blocks(`{"metadata":{"exit_code":1},"output":""}`), "ok"},
				wantRepair: new(2),
			},
			{
				name:       "split zero envelope quoting failure",
				outputs:    []any{"command not found", blocks(`{"metadata":{"exit_code":0},`, `"output":"command not found"}`)},
				wantRepair: new(2),
			},
			{
				name:       "single zero envelope quoting failure",
				outputs:    []any{"command not found", blocks(`{"metadata":{"exit_code":0},"output":"command not found"}`)},
				wantRepair: new(2),
			},
			{
				name:       "split truncated metadata envelope",
				outputs:    []any{"command not found", blocks(`{"output":"ok","met`, `adata":{"exit_code":0`)},
				wantRepair: nil,
			},
			{
				name:       "merged truncated metadata envelope",
				outputs:    []any{"command not found", blocks(`{"output":"ok","metadata":{"exit_code":0`)},
				wantRepair: nil,
			},
			{
				name:       "truncated business metadata labels preserves finding",
				outputs:    []any{blocks("command not found\n", `{"metadata":{"labels":{"app":"api"`), "ok"},
				wantRepair: new(2),
			},
			{
				name:       "js object literal after empty metadata preserves finding",
				outputs:    []any{blocks("command not found\n", `{"metadata": {}, output: getReport()}`), "ok"},
				wantRepair: new(2),
			},
			{
				name:       "split js object literal after valid metadata preserves finding",
				outputs:    []any{blocks("command not found\n", `{"metadata":{"exit_code":1},`, ` output: getReport()}`), "ok"},
				wantRepair: new(2),
			},
			{
				name:       "split truncated object with late unknown key preserves finding",
				outputs:    []any{blocks("command not found\n", `{"metadata":{"exit_code":0`, `},"kind":"Pod"`), "ok"},
				wantRepair: new(2),
			},
			{
				name: "whole live handle", outputs: []any{"command not found", blocks(`{"sess`, `ion_id":"s1"}`)},
			},
			{
				name: "nested handle in JS stdout", outputs: []any{blocks("command not found\n", `{"context":`, `{"session_id":1}`, `, output: getReport()}`), "ok"},
				wantRepair: new(2),
			},
			{
				name: "zero exit header quoting failure", outputs: []any{"command not found", blocks("Exit code: 0\n", "Wall time: 1 second\nOutput:\ncommand not found")},
				wantRepair: new(2),
			},
			{
				name: "nonzero exit header without stdout", outputs: []any{blocks("Exit code: 1\n", "Wall time: 1 second\nOutput:\n"), "ok"},
				wantRepair: new(2),
			},
			{
				name: "provider failure overrides zero exit", outputs: []any{customRetryOutput{"errored", blocks(`{"metadata":{"exit_code":0},"output":"ok"}`)}, "ok"},
				wantStatuses: [2]string{"errored"}, wantRepair: new(2),
			},
			{
				name: "log prefix is stdout", outputs: []any{"command not found", blocks("log:", `{"output":"ok","met`, `adata":{"exit_code":0`)},
				wantRepair: new(2),
			},
			{
				name: "explicit failed status", outputs: []any{customRetryOutput{"failed", blocks(`{"metadata":{"exit_code":0},"output":"ok"}`)}, "ok"},
				wantStatuses: [2]string{"failed"}, wantRepair: new(2),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				id, root := writeCodexOutputs(t, tc.outputs...)
				sid := string(parser.AgentTraeX) + ":" + id
				d := openTestDB(t)
				e := NewEngine(ctx, d, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentTraeX: {root}}, Machine: "local", FrictionEnabled: true})
				t.Cleanup(e.Close)
				checkProviderRepair(t, e, d, sid, 1, tc.wantRepair)

				for i, wantStatus := range tc.wantStatuses {
					var gotStatus string
					require.NoError(t, d.Reader().QueryRow(ctx,
						`SELECT status FROM tool_result_events WHERE session_id = ? AND tool_call_message_ordinal = ?`,
						sid, i+1,
					).Scan(&gotStatus))
					require.Equal(t, wantStatus, gotStatus, "ordinal %d status", i+1)
				}
				findings, err := d.SessionFrictionFindings(ctx, sid)
				require.NoError(t, err)
				var errorOrdinals []int
				for _, f := range findings {
					if f.Kind == "error" {
						require.NotNil(t, f.MessageOrdinal)
						errorOrdinals = append(errorOrdinals, *f.MessageOrdinal)
					}
				}
				require.Equal(t, []int{1}, errorOrdinals)
			})
		}
	})
}

func TestCodexSplitExitHeaderFrictionLookup(t *testing.T) {
	const header = "Exit code: 1\nWall time: 1 second\nOutput:\n"
	const body = "command not found"
	split := []map[string]string{{"type": "output_text", "text": header}, {"type": "output_text", "text": body}}
	for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentTraeX} {
		t.Run(string(agent), func(t *testing.T) {
			ctx := t.Context()
			id, root := writeCodexOutputs(t, header+body, split, "ok")
			d := openTestDB(t)
			e := NewEngine(ctx, d, EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", FrictionEnabled: true})
			t.Cleanup(e.Close)
			require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
			require.NoError(t, d.UpdateSessionSignals(ctx, string(agent)+":"+id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{RulesVersion: "friction-v3"}}))
			_, err := e.BackfillFriction(ctx)
			require.NoError(t, err)
			fs, err := d.SessionFrictionFindings(ctx, string(agent)+":"+id)
			require.NoError(t, err)
			want := friction.ErrorKey("exec_command", body)
			var ordinals []int
			for _, f := range fs {
				if f.Kind == "error" {
					require.NotNil(t, f.MessageOrdinal)
					ordinals = append(ordinals, *f.MessageOrdinal)
					require.Equal(t, want, f.ErrorKey)
				}
			}
			require.ElementsMatch(t, []int{1, 2}, ordinals)
			got, err := d.LookupFrictionErrors(ctx, db.FrictionLookupQuery{Text: body})
			require.NoError(t, err)
			require.Len(t, got.Patterns, 1)
			require.Equal(t, 2, got.Patterns[0].OccurrenceCount)
			require.Len(t, got.Repairs, 2)
			for _, repair := range got.Repairs {
				require.Equal(t, 3, repair.RepairOrdinal)
			}
		})
	}
}

func writeCodexRetry(t *testing.T, retries ...any) (id, root string) {
	t.Helper()
	return writeCodexOutputs(t, append([]any{"command not found"}, retries...)...)
}

type customRetryOutput struct {
	Status string `json:"status,omitempty"`
	Output any    `json:"output"`
}

func writeCodexOutputs(t *testing.T, outputs ...any) (id, root string) {
	t.Helper()
	id = "019eb791-cf7d-75c1-8439-9ed74c122b10"
	const ts = "2024-01-01T10:00:03Z"
	lines := []string{testjsonl.CodexSessionMetaJSON(id, "/workspace", "codex_cli_rs", ts), testjsonl.CodexMsgJSON("user", "run test", ts)}
	for i, s := range outputs {
		callID := fmt.Sprint("c", i)
		output := testjsonl.CodexFunctionCallOutputJSON(callID, s, ts)
		if custom, ok := s.(customRetryOutput); ok {
			payload := struct {
				customRetryOutput
				Type   string `json:"type"`
				CallID string `json:"call_id"`
			}{custom, "custom_tool_call_output", callID}
			raw, err := json.Marshal(payload)
			require.NoError(t, err)
			output = fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":%s}`, ts, raw)
		}
		switch s {
		case "missing field":
			output = fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":{"type":"function_call_output","call_id":%q}}`, ts, callID)
		case "cancelled call":
			output = fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":{"type":"custom_tool_call_output","call_id":%q,"status":"cancelled","output":""}}`, ts, callID)
		}
		lines = append(lines, testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", callID, map[string]string{"cmd": "test"}, ts), output)
	}
	return id, writeCodexTranscriptRoot(t, id, testjsonl.JoinJSONL(lines...))
}

func TestCodexImageRetry(t *testing.T) {
	for _, policy := range []config.ToolResultImages{config.ToolResultImagesKeep, config.ToolResultImagesDrop, config.ToolResultImagesOffload} {
		for _, tc := range []struct{ name, running string }{
			{"json", `{"session_id":17,"chunk_id":"c"}`},
			{"text", "Process running with session ID 17"},
		} {
			t.Run(string(policy)+"/"+tc.name, func(t *testing.T) {
				id, root := writeCodexRetry(t, []map[string]string{
					{"type": "input_text", "text": "log"},
					{"type": "input_image", "image_url": "data:image/png;base64,AAEC"},
					{"type": "output_text", "text": tc.running},
				}, "")
				d := openTestDB(t)
				e := NewEngine(t.Context(), d, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local", FrictionEnabled: true, ToolResultImages: policy, AssetsDir: t.TempDir()})
				t.Cleanup(e.Close)
				checkProviderRepair(t, e, d, "codex:"+id, 1, new(3))
			})
		}
	}
}

func TestCodexTimedErrorLookup(t *testing.T) {
	const id = "019eb791-cf7d-75c1-8439-9ed74c122b10"
	const ts = "2024-01-01T10:00:03Z"
	const plain = "build report\n--- FAIL: TestExample (0.01s)\ncommand not found"
	lines := []string{testjsonl.CodexSessionMetaJSON(id, "/workspace", "codex_cli_rs", ts), testjsonl.CodexMsgJSON("user", "run test", ts)}
	var wrappers []string
	for _, duration := range []string{"0.42", "1.23"} {
		wrappers = append(wrappers, fmt.Sprintf(`{"output":%q,"metadata":{"exit_code":1,"duration_seconds":%s}}`, plain, duration))
	}
	for i, output := range append(wrappers, "") {
		callID := fmt.Sprint("c", i)
		lines = append(lines, testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", callID, map[string]string{"cmd": "test"}, ts),
			testjsonl.CodexFunctionCallOutputJSON(callID, output, ts))
	}
	root := writeCodexTranscriptRoot(t, id, testjsonl.JoinJSONL(lines...))
	ctx := t.Context()
	d := openTestDB(t)
	e := NewEngine(ctx, d, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local", FrictionEnabled: true})
	t.Cleanup(e.Close)
	require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
	// A checkout of the previous PR head may already have stamped v5.
	require.NoError(t, d.UpdateSessionSignals(ctx, "codex:"+id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{RulesVersion: "friction-v5"}}))
	processed, err := e.BackfillFriction(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, processed)
	fs, err := d.SessionFrictionFindings(ctx, "codex:"+id)
	require.NoError(t, err)
	var texts []string
	for _, f := range fs {
		if f.Kind == "error" {
			texts = append(texts, f.Text)
			raw := friction.Signal{Kind: friction.KindError, ToolName: "exec_command", Text: f.Text}
			require.Equal(t, raw.Fingerprint(), f.Fingerprint)
		}
	}
	require.ElementsMatch(t, wrappers, texts)
	for _, query := range []string{plain, wrappers[0], "--- FAIL: TestExample"} {
		got, err := d.LookupFrictionErrors(ctx, db.FrictionLookupQuery{Text: query})
		require.NoError(t, err)
		require.Len(t, got.Patterns, 1)
		require.Equal(t, 2, got.Patterns[0].OccurrenceCount)
		require.Len(t, got.Repairs, 2)
		for _, repair := range got.Repairs {
			require.Equal(t, 3, repair.RepairOrdinal)
		}
	}
}

func TestMuseRuntimeRepair(t *testing.T) {
	items := []string{`{"type":"message","role":"user","text":"check"}`}
	for i := range 2 {
		items = append(items, fmt.Sprintf(`{"type":"function_call","call_id":"c%d","name":"check","arguments":"{\"target\":1}"}`, i), fmt.Sprintf(`{"type":"function_call_output","call_id":"c%d","success":%t,"output":"checked"}`, i, i == 1))
	}
	var body strings.Builder
	for i, v := range items {
		body.WriteString(strings.ReplaceAll(musePersonalSyncItem(i, v), "scheduler.cron", "runtime"))
	}
	root, _ := musePersonalSyncFile(t, body.String())
	d := openTestDB(t)
	e := NewEngine(t.Context(), d, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentMusePersonal: {root}}, Machine: "local", FrictionEnabled: true})
	t.Cleanup(e.Close)
	checkProviderRepair(t, e, d, "muse-personal:"+musePersonalSyncID, 1, new(2))
}
