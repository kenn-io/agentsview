//go:build linux && (amd64 || arm64) && !race

package rawderive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/forge"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// Race tracing allocates outside Go's heap and exceeds the production
// address/data limits. Run these unchanged limits with the ordinary Linux
// binary; descriptor isolation and seccomp thread checks also run under race.
func TestSandboxKernelControls(t *testing.T) {
	p, err := NewSubprocessParser(5 * time.Second)
	require.NoError(t, err)
	if err = p.Preflight(t.Context()); err != nil {
		require.ErrorIs(t, err, ErrSandboxUnavailable)
		if os.Getenv("RAW_SANDBOX_REQUIRED") == "1" {
			require.FailNow(t, "mandatory kernel isolation unavailable")
		}
		t.Skip("kernel isolation unavailable; positive controls require Linux namespace support")
	}
	t.Setenv("RAW_SANDBOX_SECRET", "must-not-inherit")
	for _, mode := range []string{"denials", "memory", "cpu"} {
		t.Run(mode, func(t *testing.T) {
			source := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(source, "input"), []byte("fixture"), 0o400))
			jail := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(jail, "source"), 0o700))
			outside := filepath.Join(t.TempDir(), "sentinel")
			require.NoError(t, os.WriteFile(outside, []byte("outside"), 0o400))
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			childCtx, stopChild := context.WithCancel(ctx)
			defer stopChild()
			cmd := exec.CommandContext(childCtx, os.Args[0], "--sandbox-kernel-test", mode, source, jail, outside)
			cmd.Env = []string{"GOMAXPROCS=2", "GOMEMLIMIT=" + parserGoMemoryLimit}
			require.NoError(t, configureParserNamespace(cmd))
			var checks map[string]bool
			err := runParserProcess(ctx, stopChild, cmd, nil, parserOutputLimit, parserErrorLimit, func(src io.Reader) error {
				return json.NewDecoder(src).Decode(&checks)
			})
			require.NotNil(t, cmd.ProcessState)
			if mode == "denials" {
				require.NoError(t, err)
				require.GreaterOrEqual(t, len(checks), 14)
				for key, value := range checks {
					assert.True(t, value, key)
				}
			} else {
				require.Error(t, err)
				// The child ended before the hang guard, so the guard's
				// cancellation did not kill it.
				require.NoError(t, ctx.Err())
				if mode == "cpu" {
					status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
					require.True(t, ok)
					assert.Equal(t, syscall.SIGKILL, status.Signal())
					// The kernel kills at the 30-second RLIMIT_CPU hard limit;
					// an early kill from the parent leaves less CPU time used.
					// The reported time can fall slightly below the limit, by
					// 0.8% on a CI runner, so allow 10%.
					cpu := cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
					assert.GreaterOrEqual(t, cpu, 27*time.Second)
				} else {
					assert.Equal(t, 2, cmd.ProcessState.ExitCode(), "Go hard allocation failure")
				}
			}
			body, err := os.ReadFile(filepath.Join(source, "input"))
			require.NoError(t, err)
			assert.Equal(t, "fixture", string(body))
			require.NoError(t, p.Preflight(t.Context()), "subsequent jobs remain usable")
		})
	}
}

// This re-executes the test binary under production memory limits. Race
// tracing can exhaust those limits while parsing the SQLite fixture.
func TestSandboxProviderJSONAndSQLite(t *testing.T) {
	p, err := NewSubprocessParser(20 * time.Second)
	require.NoError(t, err)
	if err = p.Preflight(t.Context()); err != nil {
		if os.Getenv("RAW_SANDBOX_REQUIRED") == "1" {
			require.NoError(t, err)
		}
		t.Skip("kernel isolation unavailable")
	}
	fixtures := []struct {
		name      string
		provider  parser.AgentType
		path, key string
		body      []byte
		ids       []string
	}{
		{"json", parser.AgentClaude, "project/session-a.jsonl", "/canonical/project/session-a.jsonl", []byte(`{"type":"user","timestamp":"2026-08-13T12:00:00Z","uuid":"u1","sessionId":"session-a","message":{"content":"hello"},"cwd":"/work/project"}` + "\n" + `{"type":"assistant","timestamp":"2026-08-13T12:00:01Z","uuid":"a1","parentUuid":"u1","sessionId":"session-a","message":{"content":"hi"}}` + "\n"), []string{"session-a"}},
		{"sqlite", parser.AgentForge, forge.ForgeDBFilename, forge.ForgeDBFilename, forgeSnapshotFixture(t, map[string]string{"conv-001": "2026-05-02 09:58:15", "conv-002": "2026-05-03 09:58:15"}), []string{"forge:conv-001", "forge:conv-002"}},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			ref := objectRefForBytes(t, f.body)
			m := parserTestManifest(t, f.provider, f.key, []rawsync.Entry{{Path: f.path, Type: "file", Length: int64(len(f.body)), Objects: []rawsync.ObjectRef{ref}}})
			tree, err := (Materializer{Store: &materializerStore{objects: map[rawsync.ObjectRef][]byte{ref: f.body}}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(t.Context(), m)
			require.NoError(t, err)
			defer func() { require.NoError(t, tree.Cleanup()) }()
			got, err := p.Parse(t.Context(), m, tree)
			require.NoError(t, err)
			require.Len(t, got.Outcome.Results, len(f.ids))
			assert.True(t, got.Outcome.ResultSetComplete)
			assert.Empty(t, got.Outcome.SourceErrors)
			for i, id := range f.ids {
				assert.Equal(t, id, got.Outcome.Results[i].Result.Session.ID)
				require.Len(t, got.Outcome.Results[i].Result.Messages, 2)
			}
			plain, err := NewProviderParser(providers.Factories(), "hosted")
			require.NoError(t, err)
			expected, err := plain.Parse(t.Context(), m, tree)
			require.NoError(t, err)
			assert.Equal(t, expected, got, "kernel boundary preserves complete normalized provider semantics")
		})
	}
}

func TestSandboxCodexOutcomesAboveFormerLimit(t *testing.T) {
	p, err := NewSubprocessParser(30 * time.Second)
	require.NoError(t, err)
	if err = p.Preflight(t.Context()); err != nil {
		if os.Getenv("RAW_SANDBOX_REQUIRED") == "1" {
			require.NoError(t, err)
		}
		t.Skip("kernel isolation unavailable")
	}
	for _, tc := range []struct {
		name           string
		messages, size int
	}{
		{"large_value", 1, 33 << 20},
		{"many_messages", 2048, 17 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "33333333-3333-4333-8333-333333333333"
			root := t.TempDir()
			path := filepath.Join(root, "rollout-2026-09-08T10-00-00-"+id+".jsonl")
			file, err := os.Create(path)
			require.NoError(t, err)
			_, err = io.WriteString(file, testjsonl.CodexSessionMetaJSON(id, "/work/project", "codex_cli_rs", "2026-09-08T10:00:00Z")+"\n")
			require.NoError(t, err)
			content := strings.Repeat("x", tc.size)
			for i := range tc.messages {
				role := "user"
				if i%2 != 0 {
					role = "assistant"
				}
				_, err = io.WriteString(file, testjsonl.CodexMsgJSON(role, content, "2026-09-08T10:00:01Z")+"\n")
				require.NoError(t, err)
			}
			require.NoError(t, file.Close())
			provider, ok := providers.New(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{FullSessionID: "codex:" + id})
			require.NoError(t, err)
			require.True(t, found)
			manifest, objects := manifestFromCapturePlan(t, parser.AgentCodex, provider, source)
			tree, err := (Materializer{Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: MaxMaterializedBytes}).Materialize(t.Context(), manifest)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, tree.Cleanup()) })
			out, err := p.Parse(t.Context(), manifest, tree)
			require.NoError(t, err)
			require.Len(t, out.Outcome.Results, 1)
			assert.True(t, out.Outcome.ResultSetComplete)
			assert.Empty(t, out.Outcome.SourceErrors)
			parsed := out.Outcome.Results[0]
			assert.Equal(t, parser.DataVersionCurrent, parsed.DataVersion)
			require.Len(t, parsed.Result.Messages, tc.messages)
			contentDigest := sha256.Sum256([]byte(content))
			for _, message := range parsed.Result.Messages {
				require.Equal(t, contentDigest, sha256.Sum256([]byte(message.Content)))
			}
			var wire byteCountWriter
			require.NoError(t, encodeParserOutcome(&wire, out))
			assert.Greater(t, wire.bytes, int64(32<<20), "the complete provider outcome exceeds the former IPC ceiling")
			unchanged, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, manifest.Manifest.Entries[0].Objects[0].SHA256, fmt.Sprintf("%x", sha256.Sum256(unchanged)))
			require.NoError(t, p.Preflight(t.Context()), "a large import leaves the next job usable")
		})
	}
}

type byteCountWriter struct{ bytes int64 }

func (w *byteCountWriter) Write(p []byte) (int, error) {
	w.bytes += int64(len(p))
	return len(p), nil
}

func TestSandboxAntigravityCompanions(t *testing.T) {
	p, err := NewSubprocessParser(20 * time.Second)
	require.NoError(t, err)
	sandboxErr := p.Preflight(t.Context())
	for _, workspaceSource := range []string{"history", "cache", "summaries"} {
		t.Run(workspaceSource, func(t *testing.T) {
			root := t.TempDir()
			const id = "11111111-2222-3333-4444-555555555551"
			primary := filepath.Join(root, "conversations", id+".db")
			require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
			conversation, err := sql.Open("sqlite3", primary)
			require.NoError(t, err)
			_, err = conversation.ExecContext(t.Context(), `CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_type INTEGER, status INTEGER, has_subtrajectory NUMERIC, metadata BLOB, error_details BLOB, permissions BLOB, task_details BLOB, render_info BLOB, step_payload BLOB, step_format INTEGER); INSERT INTO steps(idx,step_type,step_payload) VALUES (0,14,X'0001')`)
			require.NoError(t, err)
			require.NoError(t, conversation.Close())
			writePiDeriveFixture(t, filepath.Join(root, "conversations", id+".trajectory.json"), `{"cascadeId":"`+id+`","steps":[{"type":"CORTEX_STEP_TYPE_USER_INPUT","metadata":{"createdAt":"2026-06-10T20:40:00Z"},"userInput":{"userResponse":"Preserve the session"}},{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","metadata":{"createdAt":"2026-06-10T20:41:00Z"},"plannerResponse":{"response":"Preserved"}}]}`)
			writePiDeriveFixture(t, filepath.Join(root, "brain", id, "task.md"), "# Preserve the session")
			history := `{"conversationId":"` + id + `","display":"Preserve the session","timestamp":1779000000000}`
			cache := `{}`
			workspace := `[]`
			switch workspaceSource {
			case "history":
				history = `{"conversationId":"` + id + `","workspace":"/work/demo","display":"Preserve the session","timestamp":1779000000000}`
			case "cache":
				cache = `{"/work/demo":"` + id + `"}`
			case "summaries":
				workspace = `["file:///work/demo"]`
			}
			writePiDeriveFixture(t, filepath.Join(root, "history.jsonl"), history+"\n")
			writePiDeriveFixture(t, filepath.Join(root, "cache", "last_conversations.json"), cache)
			summaries, err := sql.Open("sqlite3", filepath.Join(root, parser.AntigravitySummariesDBName))
			require.NoError(t, err)
			_, err = summaries.ExecContext(t.Context(), `CREATE TABLE conversation_summaries(conversation_id TEXT, workspace_uris TEXT, title TEXT); INSERT INTO conversation_summaries VALUES (?, ?, 'Preserve the session')`, id, workspace)
			require.NoError(t, err)
			require.NoError(t, summaries.Close())
			provider, ok := providers.New(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			local, err := provider.Parse(parser.WithoutFilesystemProjectDiscovery(t.Context()), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			raw, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
			require.NoError(t, err)
			require.Len(t, raw.Sources, 1)
			manifest, objects := manifestFromCapturePlan(t, parser.AgentAntigravityCLI, provider, raw.Sources[0])
			tree, err := (Materializer{Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(t.Context(), manifest)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, tree.Cleanup()) })
			plain, err := NewProviderParser(providers.Factories(), "hosted")
			require.NoError(t, err)
			expected, err := plain.Parse(t.Context(), manifest, tree)
			require.NoError(t, err)
			require.Len(t, expected.Outcome.Results, 1)
			require.Len(t, local.Results, 1)
			assert.Equal(t, local.Results[0].Result.Session.Cwd, expected.Outcome.Results[0].Result.Session.Cwd)
			assert.Equal(t, local.Results[0].Result.Session.Project, expected.Outcome.Results[0].Result.Session.Project)
			assert.Equal(t, local.Results[0].Result.Messages, expected.Outcome.Results[0].Result.Messages)
			// Exercise the sandbox's change of root even without kernel isolation.
			other, err := (Materializer{Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(t.Context(), manifest)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, other.Cleanup()) })
			relocated, err := plain.Parse(t.Context(), manifest, other)
			require.NoError(t, err)
			require.Len(t, relocated.Outcome.Results, 1)
			assert.Equal(t, expected.Outcome.Results[0].Result.Session.File.Hash, relocated.Outcome.Results[0].Result.Session.File.Hash)
			t.Run("sandbox", func(t *testing.T) {
				if sandboxErr != nil {
					if os.Getenv("RAW_SANDBOX_REQUIRED") == "1" {
						require.NoError(t, sandboxErr)
					}
					t.Skip("kernel isolation unavailable")
				}
				isolated, err := p.Parse(t.Context(), manifest, tree)
				require.NoError(t, err)
				assert.Equal(t, expected, isolated)
			})
		})
	}
}
