package server_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type failingResumeModelCountsStore struct {
	readOnlyTestStore
}

func (failingResumeModelCountsStore) GetResumeModelCounts(
	context.Context, string,
) ([]db.ModelCount, error) {
	return nil, errors.New("boom")
}

type resumeCountsOnlyStore struct {
	readOnlyTestStore
}

type resumeIdentityStore struct{ readOnlyTestStore }

// memberIdentityStore answers as a hosted store does for a renamed session.
type memberIdentityStore struct{ readOnlyTestStore }

func (memberIdentityStore) GetProviderResumeID(context.Context, string) (string, error) {
	return "agent-one", nil
}

func (resumeIdentityStore) GetProviderResumeID(context.Context, string) (string, error) {
	return "implicit-abc", nil
}

func (resumeCountsOnlyStore) GetAllMessages(
	context.Context, string,
) ([]db.Message, error) {
	return nil, errors.New("unexpected GetAllMessages call")
}

func canonicalTestPath(path string) string {
	if path == "" {
		return ""
	}
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		clean = filepath.Clean(resolved)
	}
	if runtime.GOOS == "darwin" && strings.HasPrefix(clean, "/private/") {
		publicPath := filepath.Clean(strings.TrimPrefix(clean, "/private"))
		if info, err := os.Stat(publicPath); err == nil && info.IsDir() {
			return publicPath
		}
	}
	return clean
}

func assertSamePath(t *testing.T, label, got, want string) {
	t.Helper()
	got = canonicalTestPath(got)
	want = canonicalTestPath(want)
	if got == want {
		return
	}
	gotInfo, gotErr := os.Stat(got)
	wantInfo, wantErr := os.Stat(want)
	if gotErr == nil && wantErr == nil && os.SameFile(gotInfo, wantInfo) {
		return
	}
	assert.Fail(t, "path mismatch", "%s = %q, want %q", label, got, want)
}

func messagePointPromptGlob(t *testing.T, sessionID string, ordinal int) string {
	t.Helper()
	cacheDir, err := os.UserCacheDir()
	require.NoError(t, err)
	return filepath.Join(
		cacheDir,
		"agentsview",
		"claude-message-points",
		fmt.Sprintf("%s-ordinal-%d-*.txt", sessionID, ordinal),
	)
}

func TestForkFromForkSessionKeepsTheSharedConversation(t *testing.T) {
	te := setup(t)
	// The conversation splits after the first exchange, and the second path
	// splits again after its own first exchange. Each abandoned path has more
	// than three prompts, so each split becomes a session.
	b := testjsonl.NewSessionBuilder()
	at := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	exchange := func(id, parent string) string {
		at = at.Add(time.Minute)
		b.AddClaudeUserWithUUID(at.Format(time.RFC3339), "ask "+id, "u-"+id, parent)
		b.AddClaudeAssistantWithUUID(at.Add(time.Second).Format(time.RFC3339), "answer "+id, "a-"+id, "u-"+id)
		return "a-" + id
	}
	shared := exchange("shared", "")
	last := shared
	for _, id := range []string{"main1", "main2", "main3", "main4"} {
		last = exchange(id, last)
	}
	forkStart := exchange("fork1", shared)
	last = forkStart
	for _, id := range []string{"fork2", "fork3", "fork4", "fork5"} {
		last = exchange(id, last)
	}
	exchange("nested", forkStart)
	assertStatus(t, te.upload(t, "fork-ctx.jsonl", b.String(), "project=demo"), http.StatusOK)

	prompt := func(t *testing.T, sessionID string, ordinal int) string {
		t.Helper()
		removeMessagePointPrompts(t, sessionID, ordinal)
		t.Cleanup(func() { removeMessagePointPrompts(t, sessionID, ordinal) })
		assertStatus(t, te.post(t, "/api/v1/sessions/"+sessionID+"/resume",
			fmt.Sprintf(`{"command_only":true,"from_ordinal":%d,"fork_session":true}`, ordinal),
		), http.StatusOK)
		data, err := os.ReadFile(findSingleMessagePointPrompt(t, sessionID, ordinal))
		require.NoError(t, err)
		return string(data)
	}
	asks := regexp.MustCompile(`ask \w+`)

	text := prompt(t, "fork-ctx-u-fork1", 3)
	assert.Equal(t, []string{"ask shared", "ask fork1", "ask fork2"}, asks.FindAllString(text, -1))
	assert.Contains(t, text, "answer shared")
	assert.Contains(t, text, "full context")

	text = prompt(t, "fork-ctx-u-nested", 1)
	assert.Equal(t, []string{"ask shared", "ask fork1", "ask nested"}, asks.FindAllString(text, -1))

	// A branch inside a run that another session launched is stored as a
	// subagent of the session it branched from.
	fork, err := te.db.GetSessionFull(t.Context(), "fork-ctx-u-fork1")
	require.NoError(t, err)
	require.NotNil(t, fork)
	fork.RelationshipType = "subagent"
	require.NoError(t, te.db.UpsertSession(t.Context(), *fork))
	text = prompt(t, "fork-ctx-u-fork1", 1)
	assert.Equal(t, []string{"ask shared", "ask fork1"}, asks.FindAllString(text, -1))
	assert.Contains(t, text, "full context")

	// Without the parent, the prompt must not claim to be complete.
	_, err = te.db.DeleteSessions(t.Context(), []string{"fork-ctx"})
	require.NoError(t, err)
	text = prompt(t, "fork-ctx-u-fork1", 1)
	assert.Equal(t, []string{"ask fork1"}, asks.FindAllString(text, -1))
	assert.NotContains(t, text, "full context")
	assert.Contains(t, text, "messages before it could not be found")
}

func TestForkFromForkOfContinuationNeedsAProvenStart(t *testing.T) {
	te := setup(t)
	seed := func(id, relation, parent, firstParentUUID string) {
		te.seedSession(t, id, "/tmp", 2, func(s *db.Session) {
			s.Agent, s.RelationshipType = "claude", relation
			if parent != "" {
				s.ParentSessionID = &parent
			}
		})
		te.seedMessages(t, id, 2, func(i int, m *db.Message) {
			m.Content = fmt.Sprintf("text %s-%d", id, i)
			m.SourceUUID = fmt.Sprintf("%s-%d", id, i)
			m.SourceParentUUID = firstParentUUID
			if i > 0 {
				m.SourceParentUUID = id + "-0"
			}
		})
	}
	seed("origin", "", "", "")
	seed("known", "continuation", "origin", "origin-0")
	seed("known-fork", "fork", "known", "known-0")
	seed("unknown", "continuation", "origin", "not-archived")
	seed("unknown-fork", "fork", "unknown", "unknown-0")
	seed("unlinked", "continuation", "origin", "")
	seed("unlinked-fork", "fork", "unlinked", "unlinked-0")
	// A launched run continues one session and has another one as its parent.
	launched := func(id, source, firstParentUUID string) {
		seed(id, "subagent", "agent-launcher", firstParentUUID)
		run, err := te.db.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, run)
		run.ForkedFromSessionID = source
		require.NoError(t, te.db.UpsertSession(t.Context(), *run))
	}
	seed("agent-launcher", "", "", "")
	launched("launched", "origin", "origin-0")
	seed("launched-fork", "fork", "launched", "launched-0")
	launched("trimmed", "origin", "")
	seed("trimmed-fork", "fork", "trimmed", "trimmed-0")
	// A branch of a launched run is a subagent as well. Its first entry can be
	// hidden, so its ID names no stored message.
	branch := func(id, parent, path string) {
		seed(id, "subagent", parent, "origin-0")
		row, err := te.db.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, row)
		row.FilePath = &path
		require.NoError(t, te.db.UpsertSession(t.Context(), *row))
	}
	branch("origin-hidden", "origin", "/transcripts/origin.jsonl")
	branch("origin-windows", "origin", `C:\transcripts\origin.jsonl`)
	branch("origin-orphan", "agent-launcher", "/transcripts/origin.jsonl")
	seed("trashed-parent", "", "", "")
	branch("origin-restored", "trashed-parent", "/transcripts/origin.jsonl")
	require.NoError(t, te.db.SoftDeleteSession(t.Context(), "trashed-parent"))
	_, err := te.db.RestoreSession(t.Context(), "origin-restored")
	require.NoError(t, err)
	// An ordinary subagent is a conversation of its own.
	seed("agent-helper", "subagent", "origin", "")

	for _, tt := range []struct {
		id       string
		texts    []string
		complete bool
	}{
		{"known-fork", []string{"text origin-0", "text known-0", "text known-fork-0"}, true},
		{"unknown-fork", []string{"text unknown-0", "text unknown-fork-0"}, false},
		// The parser stores a background run's first own message like this.
		{"unlinked-fork", []string{"text unlinked-0", "text unlinked-fork-0"}, false},
		{"launched-fork", []string{"text origin-0", "text launched-0", "text launched-fork-0"}, true},
		{"trimmed-fork", []string{"text trimmed-0", "text trimmed-fork-0"}, false},
		{"origin-hidden", []string{"text origin-0", "text origin-hidden-0"}, true},
		{"origin-windows", []string{"text origin-0", "text origin-windows-0"}, true},
		{"origin-orphan", []string{"text origin-orphan-0"}, false},
		{"origin-restored", []string{"text origin-restored-0"}, false},
		{"agent-helper", []string{"text agent-helper-0"}, true},
	} {
		t.Run(tt.id, func(t *testing.T) {
			removeMessagePointPrompts(t, tt.id, 0)
			t.Cleanup(func() { removeMessagePointPrompts(t, tt.id, 0) })
			assertStatus(t, te.post(t, "/api/v1/sessions/"+tt.id+"/resume",
				`{"command_only":true,"from_ordinal":0,"fork_session":true}`,
			), http.StatusOK)
			data, err := os.ReadFile(findSingleMessagePointPrompt(t, tt.id, 0))
			require.NoError(t, err)
			assert.Equal(t, tt.texts, regexp.MustCompile(`text [a-z-]+-\d`).FindAllString(string(data), -1))
			assert.Equal(t, tt.complete, strings.Contains(string(data), "full context"))
		})
	}
}

func removeMessagePointPrompts(t *testing.T, sessionID string, ordinal int) {
	t.Helper()
	matches, err := filepath.Glob(
		messagePointPromptGlob(t, sessionID, ordinal),
	)
	require.NoError(t, err)
	for _, match := range matches {
		_ = os.Remove(match)
	}
}

func findSingleMessagePointPrompt(
	t *testing.T, sessionID string, ordinal int,
) string {
	t.Helper()
	matches, err := filepath.Glob(
		messagePointPromptGlob(t, sessionID, ordinal),
	)
	require.NoError(t, err)
	require.Len(t, matches, 1)
	return matches[0]
}

func assertNoMessagePointPrompts(
	t *testing.T, sessionID string, ordinal int,
) {
	t.Helper()
	matches, err := filepath.Glob(
		messagePointPromptGlob(t, sessionID, ordinal),
	)
	require.NoError(t, err)
	assert.Empty(t, matches)
}

func assertMessagePointCommandForRuntime(
	t *testing.T, command string, promptPath string,
) {
	t.Helper()

	if runtime.GOOS == "windows" {
		script := decodeMessagePointPowerShellCommandForTest(t, command)
		quotedPromptPath := powerShellSingleQuoteForTest(promptPath)
		assert.Contains(t, script,
			"Get-Content -Raw -Encoding UTF8 -LiteralPath "+
				quotedPromptPath)
		assert.Contains(t, script,
			"Remove-Item -LiteralPath "+quotedPromptPath+
				" -Force -ErrorAction SilentlyContinue")
		assert.NotContains(t, command, " < ")
		assert.NotContains(t, command, "rm -f --")
		assert.NotContains(t, script, " < ")
		assert.NotContains(t, script, "rm -f --")
		return
	}
	assert.Contains(t, command, "claude <")
	assert.Contains(t, command, "rm -f --")
}

func decodeMessagePointPowerShellCommandForTest(
	t *testing.T, command string,
) string {
	t.Helper()

	const prefix = "powershell.exe -NoProfile -EncodedCommand "
	require.True(t, strings.HasPrefix(command, prefix), "command = %q", command)
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(command, prefix))
	require.NoError(t, err)
	require.Zero(t, len(raw)%2, "UTF-16LE byte length must be even")

	codeUnits := make([]uint16, len(raw)/2)
	for i := range codeUnits {
		codeUnits[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	return string(utf16.Decode(codeUnits))
}

func powerShellSingleQuoteForTest(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func TestResumeRemoteCommandOnly(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "devbox1~claude:abc-123", "remote-project", 1, func(s *db.Session) {
		s.Agent = "claude"
		s.Cwd = "/home/user/project"
	})
	w := te.post(t, "/api/v1/sessions/devbox1~claude:abc-123/resume", `{"command_only":true}`)
	t.Logf("status=%d body=%s", w.Code, w.Body.String())
	require.Equal(t, http.StatusOK, w.Code)
	var resp struct {
		Launched bool   `json:"launched"`
		Command  string `json:"command"`
		Cwd      string `json:"cwd"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.False(t, resp.Launched)
	assert.Equal(t, "cd '/home/user/project' && claude --resume abc-123", resp.Command)
	assert.Equal(t, "/home/user/project", resp.Cwd)
	assert.NotContains(t, resp.Command, "~")
}

func TestResumeRemotePiWindowsCommandOnly(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "devbox1~pi:session-1", "remote-project", 1, func(s *db.Session) {
		s.Agent = "pi"
		s.Cwd = `C:\work\app`
		path := `devbox1:C:\Users\O'Brien\.pi\s.jsonl`
		s.FilePath = &path
	})
	te.seedSession(t, "devbox1~pi:session-2", "remote-project", 1, func(s *db.Session) {
		s.Agent = "pi"
		path := `devbox1:C:\Users\O'Brien\.pi\t.jsonl`
		s.FilePath = &path
	})
	for id, want := range map[string]string{
		"devbox1~pi:session-1": `Set-Location -LiteralPath 'C:\work\app' -ErrorAction Stop; pi --session 'C:\Users\O''Brien\.pi\s.jsonl'`,
		"devbox1~pi:session-2": `pi --session 'C:\Users\O''Brien\.pi\t.jsonl'`,
	} {
		w := te.post(t, "/api/v1/sessions/"+id+"/resume", `{"command_only":true}`)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Command string `json:"command"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, want, resp.Command, id)
	}
}

func TestAntigravityResume(t *testing.T) {
	te := setup(t)
	w := te.post(t, "/api/v1/config/terminal", `{"mode":"custom","custom_bin":"agentsview-test-terminal-missing"}`)
	assertStatus(t, w, http.StatusOK)
	for _, tc := range []struct{ name, cwd string }{
		{"empty", ""},
		{"deleted", filepath.Join(t.TempDir(), "deleted")},
	} {
		for _, request := range []struct{ name, body string }{
			{"command", `{"command_only":true}`},
			{"launch", `{}`},
		} {
			t.Run(tc.name+"/"+request.name, func(t *testing.T) {
				id := "antigravity-cli:" + tc.name + "-" + request.name
				te.seedSession(t, id, "project", 1, func(s *db.Session) { s.Agent = "antigravity-cli"; s.Cwd = tc.cwd })
				w := te.post(t, "/api/v1/sessions/"+id+"/resume", request.body)
				assertStatus(t, w, http.StatusConflict)
			})
		}
	}
	t.Run("remote empty workspace", func(t *testing.T) {
		id := "host~antigravity-cli:empty"
		te.seedSession(t, id, "project", 1, func(s *db.Session) { s.Agent = "antigravity-cli"; s.Cwd = "" })
		w := te.post(t, "/api/v1/sessions/"+id+"/resume", `{"command_only":true}`)
		assertStatus(t, w, http.StatusConflict)
	})
	for _, id := range []string{"antigravity-cli:implicit-abc", "host~antigravity-cli:implicit-abc"} {
		t.Run(id, func(t *testing.T) {
			te.seedSession(t, id, "project", 1, func(s *db.Session) { s.Agent = "antigravity-cli" })
			w := te.post(t, "/api/v1/sessions/"+id+"/resume", `{"command_only":true}`)
			assertStatus(t, w, http.StatusBadRequest)
		})
	}
	t.Run("hosted implicit variant", func(t *testing.T) {
		te := setup(t)
		id := "antigravity-cli:implicit-abc~cohort"
		te.seedSession(t, id, "project", 1, func(s *db.Session) { s.Agent = "antigravity-cli" })
		cfg := config.Config{Host: "127.0.0.1", DataDir: te.dataDir, WriteTimeout: 30 * time.Second}
		srv := server.New(cfg, resumeIdentityStore{readOnlyTestStore{Store: te.db}}, nil)
		te.handler = wrapTestHandler(cfg, srv.Handler())
		w := te.post(t, "/api/v1/sessions/"+id+"/resume", `{"command_only":true}`)
		assertStatus(t, w, http.StatusBadRequest)
	})
	t.Run("copied command uses selected directory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX shell command")
		}
		workspace := filepath.Join(t.TempDir(), "workspace's folder")
		require.NoError(t, os.Mkdir(workspace, 0o755))
		bin := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\npwd\nprintf '%s\\n' \"$@\"\n"), 0o755))
		id := "11111111-2222-4333-8444-555555555555"
		te.seedSession(t, "antigravity-cli:"+id, "project", 1, func(s *db.Session) {
			s.Agent = "antigravity-cli"
			s.Cwd = workspace
		})
		w := te.post(t, "/api/v1/sessions/antigravity-cli:"+id+"/resume", `{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Command string `json:"command"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		cmd := exec.CommandContext(t.Context(), "sh", "-c", resp.Command)
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.Output()
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		require.Len(t, lines, 3)
		assertSamePath(t, "working directory", lines[0], workspace)
		assert.Equal(t, []string{"--conversation", id}, lines[1:])
	})
	t.Run("remote Windows workspace with apostrophe", func(t *testing.T) {
		te.seedSession(t, "host~antigravity-cli:windows", "project", 1, func(s *db.Session) {
			s.Agent = "antigravity-cli"
			s.Cwd = `C:\work\it's project`
		})
		w := te.post(t, "/api/v1/sessions/host~antigravity-cli:windows/resume", `{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Command string `json:"command"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, `Set-Location -LiteralPath 'C:\work\it''s project' -ErrorAction Stop; agy --conversation windows`, resp.Command)
	})
}

func TestAntigravityResumeSourceAndWorkspace(t *testing.T) {
	te := setup(t)
	w := te.post(t, "/api/v1/config/terminal", `{"mode":"custom","custom_bin":"agentsview-test-terminal-missing"}`)
	assertStatus(t, w, http.StatusOK)
	workspace := t.TempDir()
	assertWorkspace := func(t *testing.T, body []byte, workspace string) {
		t.Helper()
		var resp struct {
			Cwd     string `json:"cwd"`
			Command string `json:"command"`
		}
		require.NoError(t, json.Unmarshal(body, &resp))
		assert.Equal(t, workspace, resp.Cwd)
		assert.Contains(t, resp.Command, workspace)
	}
	const conversation = "11111111-2222-4333-8444-555555555555.db"
	for _, tc := range []struct {
		name, path, body string
		status           int
	}{
		{"copy default profile", "/home/example/.gemini/antigravity-cli/conversations/" + conversation, `{"command_only":true}`, http.StatusOK},
		{"copy windows profile", `C:\Users\example\.gemini\antigravity-cli\conversations\` + conversation, `{"command_only":true}`, http.StatusOK},
		{"copy isolated profile", "/home/example/.t3/userdata/providers/antigravity/instance/antigravity-acp/conversations/" + conversation, `{"command_only":true}`, http.StatusConflict},
		{"launch isolated profile", "/home/example/.t3/userdata/providers/antigravity/instance/antigravity-acp/conversations/" + conversation, `{}`, http.StatusConflict},
		{"copy isolated windows profile", `C:\Users\example\.t3\userdata\providers\antigravity\instance\antigravity-acp\conversations\` + conversation, `{"command_only":true}`, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "antigravity-cli:" + strings.ReplaceAll(tc.name, " ", "-")
			te.seedSession(t, id, "project", 1, func(s *db.Session) {
				s.Agent = "antigravity-cli"
				s.Cwd = workspace
				s.FilePath = &tc.path
			})
			w := te.post(t, "/api/v1/sessions/"+id+"/resume", tc.body)
			assertStatus(t, w, tc.status)
			if tc.status == http.StatusOK {
				assertWorkspace(t, w.Body.Bytes(), workspace)
			} else if strings.Contains(tc.name, "isolated") {
				assert.Contains(t, w.Body.String(), "isolated profiles")
			}
		})
	}
	t.Run("copy from mirror", func(t *testing.T) {
		workspace := filepath.Join(t.TempDir(), "remote-workspace")
		id := "antigravity-cli:mirror"
		te.seedSession(t, id, "project", 1, func(s *db.Session) { s.Agent = "antigravity-cli"; s.Cwd = workspace })
		cfg := config.Config{Host: "127.0.0.1", DataDir: te.dataDir, WriteTimeout: 30 * time.Second}
		srv := server.New(cfg, readOnlyTestStore{Store: te.db}, nil)
		te.handler = wrapTestHandler(cfg, srv.Handler())
		w := te.post(t, "/api/v1/sessions/"+id+"/resume", `{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		assertWorkspace(t, w.Body.Bytes(), workspace)
	})
}

func TestResumeSession(t *testing.T) {
	// Message-point forks write prompt files to os.UserCacheDir.
	cacheHome := t.TempDir()
	t.Setenv("HOME", cacheHome)           // macOS
	t.Setenv("XDG_CACHE_HOME", cacheHome) // Linux
	t.Setenv("LocalAppData", cacheHome)   // Windows
	te := setup(t)

	t.Run("remote launch guard", func(t *testing.T) {
		te.seedSession(t, "devbox1~claude:guard", "remote", 1, func(s *db.Session) { s.Agent = "claude" })
		for _, body := range []string{`{}`, `{"command_only":false}`, `{"opener_id":"claude-desktop"}`, `{"opener_id":"missing-terminal"}`, `{"command_only":true,"fork_session":true,"from_ordinal":0}`} {
			w := te.post(t, "/api/v1/sessions/devbox1~claude:guard/resume", body)
			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.JSONEq(t, `{"error":"cannot resume remote session"}`, w.Body.String())
		}
	})

	t.Run("transcript deleted by the agent", func(t *testing.T) {
		claudeDir := filepath.Join(te.dataDir, "claude")
		projectA := filepath.Join(claudeDir, "project-a")
		projectB := filepath.Join(claudeDir, "project-b")
		require.NoError(t, os.MkdirAll(projectA, 0o755))
		require.NoError(t, os.MkdirAll(projectB, 0o755))
		transcript := filepath.Join(projectA, "gone-transcript.jsonl")
		moved := filepath.Join(projectB, "gone-transcript.jsonl")
		require.NoError(t, os.WriteFile(transcript, []byte("{}\n"), 0o600))
		te.seedSession(t, "gone-transcript", "project", 1, func(s *db.Session) {
			s.Agent = "claude"
			s.FilePath = &transcript
		})
		te.seedMessages(t, "gone-transcript", 1)
		assertStatus(t, te.post(t, "/api/v1/config/terminal", `{"mode":"clipboard"}`), http.StatusOK)
		url := "/api/v1/sessions/gone-transcript/resume"

		require.NoError(t, os.Rename(transcript, moved))
		assertStatus(t, te.post(t, url, `{"command_only":true}`), http.StatusOK)

		require.NoError(t, os.Remove(moved))
		for _, body := range []string{`{}`, `{"command_only":true}`, `{"opener_id":"claude-desktop"}`} {
			w := te.post(t, url, body)
			assert.Equal(t, http.StatusConflict, w.Code)
			assert.JSONEq(t, `{"code":"transcript_missing","error":"original transcript is gone"}`, w.Body.String())
		}
		// A message-point fork is built from the archived messages.
		assertStatus(t, te.post(t, url, `{"command_only":true,"fork_session":true,"from_ordinal":0}`), http.StatusOK)
	})

	t.Run("transcript in an unreadable project folder", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a folder the test user can't read")
		}
		project := filepath.Join(te.dataDir, "claude", "locked-project")
		require.NoError(t, os.MkdirAll(project, 0o755))
		transcript := filepath.Join(project, "locked-transcript.jsonl")
		require.NoError(t, os.WriteFile(transcript, []byte("{}\n"), 0o600))
		te.seedSession(t, "locked-transcript", "project", 1, func(s *db.Session) {
			s.Agent = "claude"
			s.FilePath = &transcript
		})
		require.NoError(t, os.Chmod(project, 0))
		t.Cleanup(func() { require.NoError(t, os.Chmod(project, 0o755)) })
		assertStatus(t, te.post(t, "/api/v1/sessions/locked-transcript/resume", `{"command_only":true}`), http.StatusOK)
	})

	t.Run("remote unsupported agent", func(t *testing.T) {
		te.seedSession(t, "devbox1~unsupported", "remote", 1, func(s *db.Session) { s.Agent = "vscode-copilot" })
		w := te.post(t, "/api/v1/sessions/devbox1~unsupported/resume", `{"command_only":true}`)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.JSONEq(t, `{"error":"agent \"vscode-copilot\" does not support resume"}`, w.Body.String())
	})

	t.Run("remote deleted row precedes guard", func(t *testing.T) {
		te.seedSession(t, "devbox1~deleted", "remote", 1)
		require.NoError(t, te.db.SoftDeleteSession(t.Context(), "devbox1~deleted"))
		for _, body := range []string{`{}`, `{"command_only":true}`} {
			w := te.post(t, "/api/v1/sessions/devbox1~deleted/resume", body)
			assert.Equal(t, http.StatusNotFound, w.Code)
		}
	})

	t.Run("local namespace false positive", func(t *testing.T) {
		te.seedSession(t, "codex:local-id", "remote-project", 1, func(s *db.Session) {
			s.Agent = "codex"
			s.Machine = "devbox1~remote"
		})
		assertStatus(t, te.post(t, "/api/v1/config/terminal", `{"mode":"clipboard"}`), http.StatusOK)
		for _, body := range []string{`{}`, `{"command_only":true}`} {
			w := te.post(t, "/api/v1/sessions/codex:local-id/resume", body)
			assert.Equal(t, http.StatusOK, w.Code)
			assert.JSONEq(t, `{"launched":false,"command":"codex resume local-id"}`, w.Body.String())
		}
	})

	t.Run("codex revert page resumes its thread", func(t *testing.T) {
		const (
			thread = "11111111-1111-4111-8111-111111111111"
			pageID = "codex:" + thread + "_22222222-2222-4222-8222-222222222222"
		)
		deleted := filepath.Join(t.TempDir(), "deleted-rollout.jsonl")
		te.seedSession(t, pageID, "remote-project", 1, func(s *db.Session) {
			s.Agent = "codex"
			s.FilePath = &deleted
		})
		assertStatus(t, te.post(t, "/api/v1/config/terminal", `{"mode":"clipboard"}`), http.StatusOK)
		w := te.post(t, "/api/v1/sessions/"+pageID+"/resume", `{}`)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.JSONEq(t, `{"launched":false,"command":"codex resume `+thread+`"}`, w.Body.String())
	})

	// Seed a claude session with an absolute project path.
	projectDir := t.TempDir()
	te.seedSession(t, "sess-1", projectDir, 5, func(s *db.Session) {
		s.Agent = "claude"
	})

	t.Run("claude_recorded_model", func(t *testing.T) {
		te.seedSession(t, "claude-model", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "claude-model", 3, func(i int, m *db.Message) {
			if i == 1 {
				m.Model = "claude sonnet"
			}
		})
		w := te.post(t, "/api/v1/sessions/claude-model/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp resumeTestResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Contains(t, resp.Command, "claude --resume claude-model --model 'claude sonnet'")
	})

	// On a Windows runner the project directory is a Windows path, so the copied command is PowerShell-quoted.
	quotedModel := `'x'"'"'$(command)'`
	if runtime.GOOS == "windows" {
		quotedModel = `'x''$(command)'`
	}

	t.Run("claude_recorded_model_shell_quoted", func(t *testing.T) {
		te.seedSession(t, "claude-model-quoted", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "claude-model-quoted", 3, func(i int, m *db.Message) {
			if i == 1 {
				m.Model = "x'$(command)"
			}
		})
		w := te.post(t, "/api/v1/sessions/claude-model-quoted/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp resumeTestResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Contains(
			t,
			resp.Command,
			"claude --resume claude-model-quoted --model "+quotedModel,
		)
	})

	t.Run("codex_recorded_model", func(t *testing.T) {
		te.seedSession(t, "codex-model", projectDir, 3, func(s *db.Session) {
			s.Agent = "codex"
		})
		te.seedMessages(t, "codex-model", 3, func(i int, m *db.Message) {
			if i == 1 {
				m.Model = "o3-mini"
			}
		})
		w := te.post(t, "/api/v1/sessions/codex-model/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp resumeTestResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "codex resume codex-model -m o3-mini", resp.Command)
	})

	t.Run("codex_recorded_model_shell_quoted", func(t *testing.T) {
		te.seedSession(t, "codex-model-quoted", projectDir, 3, func(s *db.Session) {
			s.Agent = "codex"
		})
		te.seedMessages(t, "codex-model-quoted", 3, func(i int, m *db.Message) {
			if i == 1 {
				m.Model = "x'$(command)"
			}
		})
		w := te.post(t, "/api/v1/sessions/codex-model-quoted/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp resumeTestResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Contains(
			t,
			resp.Command,
			"codex resume codex-model-quoted -m "+quotedModel,
		)
	})

	t.Run("mixed_model", func(t *testing.T) {
		te.seedSession(t, "mixed-model", projectDir, 5, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "mixed-model", 5, func(i int, m *db.Message) {
			switch i {
			case 1:
				m.Model = "mixed-model-tie-z"
			case 3:
				m.Model = "mixed-model-tie-a"
			}
		})
		w := te.post(t, "/api/v1/sessions/mixed-model/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp resumeTestResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Contains(t, resp.Command, "claude --resume mixed-model --model mixed-model-tie-a")
	})

	t.Run("no_recorded_model", func(t *testing.T) {
		w := te.post(t, "/api/v1/sessions/sess-1/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp resumeTestResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Contains(t, resp.Command, "claude --resume sess-1")
		assert.NotContains(t, resp.Command, "--model")
	})

	t.Run("command only", func(t *testing.T) {
		w := te.post(t,
			"/api/v1/sessions/sess-1/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
			Cwd      string `json:"cwd"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched, "expected launched=false for command_only")
		assert.NotEmpty(t, resp.Command)
		assertSamePath(t, "cwd", resp.Cwd, projectDir)
	})

	t.Run("fork session command only", func(t *testing.T) {
		w := te.post(t,
			"/api/v1/sessions/sess-1/resume",
			`{"command_only":true,"fork_session":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
			Cwd      string `json:"cwd"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched, "expected launched=false for command_only")
		assert.Contains(t, resp.Command, "claude --resume sess-1 --fork-session")
		assertSamePath(t, "cwd", resp.Cwd, projectDir)
	})

	t.Run("not found", func(t *testing.T) {
		w := te.post(t,
			"/api/v1/sessions/nonexistent/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusNotFound)
	})

	t.Run("copilot command only", func(t *testing.T) {
		projectDir := t.TempDir()
		// Use a prefixed ID to exercise the agent-prefix stripping
		// logic (e.g. "copilot:abc123" → raw ID "abc123").
		te.seedSession(t, "copilot:abc123", projectDir, 3, func(s *db.Session) {
			s.Agent = "copilot"
		})
		w := te.post(t,
			"/api/v1/sessions/copilot:abc123/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched, "expected launched=false for command_only")
		assert.Equal(t, "copilot --resume=abc123", resp.Command)
	})

	t.Run("copilot ignores model-bearing messages", func(t *testing.T) {
		projectDir := t.TempDir()
		te.seedSession(t, "copilot:model-bearing", projectDir, 3, func(s *db.Session) {
			s.Agent = "copilot"
		})
		te.seedMessages(t, "copilot:model-bearing", 3, func(i int, m *db.Message) {
			if i == 1 {
				m.Role = "assistant"
				m.Model = "model-bearing-non-target"
			}
		})
		w := te.post(t,
			"/api/v1/sessions/copilot:model-bearing/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched, "expected launched=false for command_only")
		assert.Equal(t, "copilot --resume=model-bearing", resp.Command)
	})

	for _, tc := range []struct {
		name     string
		readOnly bool
	}{
		{name: "gemini_command_only"},
		{name: "gemini_read_only_without_host", readOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := te
			cwd := t.TempDir()
			if tc.readOnly {
				env = setupPGMode(t)
				cwd = filepath.Join(cwd, "remote project")
			}
			env.seedSession(t, "gemini:abc-123", "project", 1, func(s *db.Session) {
				s.Agent = "gemini"
				s.Cwd = cwd
			})
			w := env.post(t, "/api/v1/sessions/gemini:abc-123/resume", `{"command_only":true}`)
			assertStatus(t, w, http.StatusOK)
			var resp struct {
				Command string `json:"command"`
				Cwd     string `json:"cwd"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			if tc.readOnly {
				assert.Equal(t, cwd, resp.Cwd)
			} else {
				assertSamePath(t, "cwd", resp.Cwd, cwd)
			}
			assert.Equal(t, resumeInDir(resp.Cwd, "gemini --resume abc-123"), resp.Command)
		})
	}

	t.Run("kiro current-store command only", func(t *testing.T) {
		projectDir := t.TempDir()
		te.seedSession(t, "kiro:sqlite-chat", "kiro_app", 3, func(s *db.Session) {
			s.Agent = "kiro"
			s.Cwd = projectDir
		})
		w := te.post(t,
			"/api/v1/sessions/kiro:sqlite-chat/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
			Cwd      string `json:"cwd"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched, "expected launched=false for command_only")
		cmdPrefix, cmdSuffix := "cd '", "' && kiro-cli chat --resume-id sqlite-chat"
		if runtime.GOOS == "windows" {
			cmdPrefix, cmdSuffix = "Set-Location -LiteralPath '", "' -ErrorAction Stop; kiro-cli chat --resume-id sqlite-chat"
		}
		if !strings.HasPrefix(resp.Command, cmdPrefix) ||
			!strings.HasSuffix(resp.Command, cmdSuffix) {
			assert.Fail(t, "command shape mismatch",
				"command = %q, want %q...%q",
				resp.Command, cmdPrefix, cmdSuffix)
		} else {
			commandCwd := strings.TrimSuffix(
				strings.TrimPrefix(resp.Command, cmdPrefix),
				cmdSuffix,
			)
			assertSamePath(t, "command cwd", commandCwd, projectDir)
		}
		assertSamePath(t, "cwd", resp.Cwd, projectDir)
	})

	t.Run("pi_command_only", func(t *testing.T) {
		projectDir := filepath.Join(t.TempDir(), "project~1")
		require.NoError(t, os.Mkdir(projectDir, 0o755))
		v1Path := filepath.Join(projectDir, "2025-01-01T09-00-00-000Z_parent-uuid.jsonl")
		remotePath := "/home/user/.pi/agent/sessions/session-1.jsonl"
		remoteV1Path := "/home/user/.pi/agent/sessions/2025-01-01T09-00-00-000Z_parent-uuid.jsonl"
		te.seedSession(t, "pi:session-1", "pi-project", 3, func(s *db.Session) {
			s.Agent = "pi"
			s.Cwd = projectDir
		})
		te.seedSession(t, "pi:$(whoami)", "pi-project", 3, func(s *db.Session) {
			s.Agent = "pi"
			s.Cwd = projectDir
		})
		te.seedSession(t, "devbox1~pi:session-1", "remote-project", 3, func(s *db.Session) {
			s.Agent = "pi"
			s.Cwd = "/home/user/project"
			storedPath := "devbox1:" + remotePath
			s.FilePath = &storedPath
		})
		te.seedSession(t, "devbox1~pi:2025-01-01T09-00-00-000Z_parent-uuid", "remote-project", 3, func(s *db.Session) {
			s.Agent = "pi"
			s.Cwd = "/home/user/project"
			storedPath := "devbox1:" + remoteV1Path
			s.FilePath = &storedPath
		})
		te.seedSession(t, "pi:2025-01-01T09-00-00-000Z_parent-uuid", "pi-project", 3, func(s *db.Session) {
			s.Agent = "pi"
			s.Cwd = projectDir
			s.FilePath = &v1Path
		})

		for _, tt := range []struct {
			name       string
			id         string
			wantCwd    string
			wantSuffix string
		}{
			{
				name:       "local session",
				id:         "pi:session-1",
				wantCwd:    projectDir,
				wantSuffix: "pi --session session-1",
			},
			{
				name:       "local shell metacharacter",
				id:         "pi:$(whoami)",
				wantCwd:    projectDir,
				wantSuffix: "pi --session '$(whoami)'",
			},
			{
				name:       "remote session",
				id:         "devbox1~pi:session-1",
				wantCwd:    "/home/user/project",
				wantSuffix: "pi --session '" + remotePath + "'",
			},
			{
				name:       "remote v1 session strips storage host",
				id:         "devbox1~pi:2025-01-01T09-00-00-000Z_parent-uuid",
				wantCwd:    "/home/user/project",
				wantSuffix: "pi --session '" + remoteV1Path + "'",
			},
			{
				name:       "v1 session uses file path",
				id:         "pi:2025-01-01T09-00-00-000Z_parent-uuid",
				wantCwd:    projectDir,
				wantSuffix: "pi --session '" + v1Path + "'",
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				w := te.post(t,
					"/api/v1/sessions/"+tt.id+"/resume",
					`{"command_only":true}`,
				)
				t.Logf("id=%s command=%s", tt.id, w.Body.String())
				assertStatus(t, w, http.StatusOK)
				var resp struct {
					Launched bool   `json:"launched"`
					Command  string `json:"command"`
					Cwd      string `json:"cwd"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.False(t, resp.Launched, "expected launched=false for command_only")
				assert.Equal(t, resumeInDir(tt.wantCwd, tt.wantSuffix), resp.Command)
				assert.Equal(t, tt.wantCwd, resp.Cwd)
			})
		}
	})

	t.Run("claude desktop rejects non-claude agent", func(t *testing.T) {
		te.seedSession(t, "codex-desk", t.TempDir(), 3, func(s *db.Session) {
			s.Agent = "codex"
		})
		w := te.post(t,
			"/api/v1/sessions/codex-desk/resume",
			`{"opener_id":"claude-desktop"}`,
		)
		assertStatus(t, w, http.StatusBadRequest)
	})

	t.Run("cursor command only", func(t *testing.T) {
		projectDir := t.TempDir()
		runDir := filepath.Join(projectDir, "frontend")
		require.NoError(t, os.MkdirAll(runDir, 0o755))
		runDirJSON := stringutil.QuoteJSON(runDir)
		sessionFile := filepath.Join(t.TempDir(), "cursor.jsonl")
		content := `{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"pwd","working_directory":` +
			runDirJSON + `}}]}}` + "\n"
		require.NoError(t, os.WriteFile(sessionFile, []byte(content), 0o644))
		te.seedSession(t, "cursor:chat-1", projectDir, 3, func(s *db.Session) {
			s.Agent = "cursor"
			s.FilePath = &sessionFile
		})
		w := te.post(t,
			"/api/v1/sessions/cursor:chat-1/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
			Cwd      string `json:"cwd"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched, "expected launched=false for command_only")
		wantProjectDir := canonicalTestPath(projectDir)
		assert.Equal(t, "cursor agent --resume chat-1 --workspace '"+wantProjectDir+"'",
			resp.Command)
		assertSamePath(t, "cwd", resp.Cwd, runDir)
	})

	t.Run("cursor command only omits unresolved workspace", func(t *testing.T) {
		runDir := filepath.Join(t.TempDir(), "frontend")
		require.NoError(t, os.MkdirAll(runDir, 0o755))
		runDirJSON := stringutil.QuoteJSON(runDir)
		sessionFile := filepath.Join(t.TempDir(), "cursor.jsonl")
		content := `{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"pwd","working_directory":` +
			runDirJSON + `}}]}}` + "\n"
		require.NoError(t, os.WriteFile(sessionFile, []byte(content), 0o644))
		te.seedSession(t, "cursor:chat-2", "li_tools", 3, func(s *db.Session) {
			s.Agent = "cursor"
			s.FilePath = &sessionFile
		})
		w := te.post(t,
			"/api/v1/sessions/cursor:chat-2/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
			Cwd      string `json:"cwd"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched, "expected launched=false for command_only")
		assert.Equal(t, "cursor agent --resume chat-2", resp.Command)
		assertSamePath(t, "cwd", resp.Cwd, runDir)
	})

	t.Run("unsupported agent", func(t *testing.T) {
		te.seedSession(t, "vscode-1", "/tmp", 3, func(s *db.Session) {
			s.Agent = "vscode-copilot"
		})
		w := te.post(t,
			"/api/v1/sessions/vscode-1/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusBadRequest)
	})

	t.Run("message point command only", func(t *testing.T) {
		removeMessagePointPrompts(t, "sess-2", 1)

		te.seedSession(t, "sess-2", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "sess-2", 3)

		w := te.post(t,
			"/api/v1/sessions/sess-2/resume",
			`{"command_only":true,"from_ordinal":1,"fork_session":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
			Cwd      string `json:"cwd"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched, "expected launched=false for command_only")
		promptPath := findSingleMessagePointPrompt(t, "sess-2", 1)
		assertMessagePointCommandForRuntime(t, resp.Command, promptPath)
		if runtime.GOOS != "windows" {
			assert.Contains(t, resp.Command, "< '")
		}
		assertSamePath(t, "cwd", resp.Cwd, projectDir)

		if runtime.GOOS != "windows" {
			idx := strings.LastIndex(resp.Command, "< ")
			require.Positive(t, idx, "command = %q", resp.Command)
			extracted := strings.TrimSpace(resp.Command[idx+2:])
			if semi := strings.Index(extracted, ";"); semi >= 0 {
				extracted = strings.TrimSpace(extracted[:semi])
			}
			extracted = strings.TrimPrefix(extracted, "'")
			extracted = strings.TrimSuffix(extracted, "'")
			assertSamePath(t, "prompt file", extracted, promptPath)
		}

		data, err := os.ReadFile(promptPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Remove(promptPath) })
		text := string(data)
		assert.Contains(t, text, "Message A")
		assert.Contains(t, text, "Message B")
		assert.NotContains(t, text, "Message C")
	})

	t.Run("message point command only finds sparse ordinals", func(t *testing.T) {
		removeMessagePointPrompts(t, "sess-sparse", 3)

		te.seedSession(t, "sess-sparse", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "sess-sparse", 3, func(i int, m *db.Message) {
			if i == 2 {
				m.Ordinal = 3
				m.Content = "Message D"
			}
		})

		w := te.post(t,
			"/api/v1/sessions/sess-sparse/resume",
			`{"command_only":true,"from_ordinal":3,"fork_session":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
			Cwd      string `json:"cwd"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched, "expected launched=false for command_only")
		promptPath := findSingleMessagePointPrompt(t, "sess-sparse", 3)
		assertMessagePointCommandForRuntime(t, resp.Command, promptPath)
		assertSamePath(t, "cwd", resp.Cwd, projectDir)
		t.Cleanup(func() { _ = os.Remove(promptPath) })

		data, err := os.ReadFile(promptPath)
		require.NoError(t, err)
		text := string(data)
		assert.Contains(t, text, "Message A")
		assert.Contains(t, text, "Message B")
		assert.Contains(t, text, "Message D")
	})

	t.Run("message point rejects unsupported agents", func(t *testing.T) {
		removeMessagePointPrompts(t, "codex-desk", 0)

		te.seedSession(t, "codex-desk", t.TempDir(), 3, func(s *db.Session) {
			s.Agent = "codex"
		})
		w := te.post(t,
			"/api/v1/sessions/codex-desk/resume",
			`{"command_only":true,"from_ordinal":0,"fork_session":true}`,
		)
		assertStatus(t, w, http.StatusBadRequest)
		assertNoMessagePointPrompts(t, "codex-desk", 0)
	})

	t.Run("message point requires fork session", func(t *testing.T) {
		removeMessagePointPrompts(t, "sess-need-fork", 0)

		te.seedSession(t, "sess-need-fork", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "sess-need-fork", 3)

		w := te.post(t,
			"/api/v1/sessions/sess-need-fork/resume",
			`{"command_only":true,"from_ordinal":0}`,
		)
		assertStatus(t, w, http.StatusBadRequest)
		assertNoMessagePointPrompts(t, "sess-need-fork", 0)
	})

	t.Run("message point rejects opener id", func(t *testing.T) {
		removeMessagePointPrompts(t, "sess-opener", 0)

		te.seedSession(t, "sess-opener", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "sess-opener", 3)

		w := te.post(t,
			"/api/v1/sessions/sess-opener/resume",
			`{"command_only":true,"from_ordinal":0,"fork_session":true,"opener_id":"claude-desktop"}`,
		)
		assertStatus(t, w, http.StatusBadRequest)
		assertNoMessagePointPrompts(t, "sess-opener", 0)
	})

	t.Run("message point rejects missing ordinals", func(t *testing.T) {
		removeMessagePointPrompts(t, "sess-3", 99)

		te.seedSession(t, "sess-3", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "sess-3", 3)
		w := te.post(t,
			"/api/v1/sessions/sess-3/resume",
			`{"command_only":true,"from_ordinal":99,"fork_session":true}`,
		)
		assertStatus(t, w, http.StatusNotFound)
		assertNoMessagePointPrompts(t, "sess-3", 99)
	})

	t.Run("message point remote launch rejects before writing prompt", func(t *testing.T) {
		te := setupPGMode(t)
		removeMessagePointPrompts(t, "sess-remote", 1)

		te.seedSession(t, "sess-remote", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "sess-remote", 3)

		w := te.post(t,
			"/api/v1/sessions/sess-remote/resume",
			`{"from_ordinal":1,"fork_session":true}`,
		)
		assertStatus(t, w, http.StatusNotImplemented)
		assertNoMessagePointPrompts(t, "sess-remote", 1)
	})

	t.Run("message point command only works in read only mode", func(t *testing.T) {
		te := setupPGMode(t)
		removeMessagePointPrompts(t, "sess-remote-copy", 1)

		te.seedSession(t, "sess-remote-copy", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "sess-remote-copy", 3)

		w := te.post(t,
			"/api/v1/sessions/sess-remote-copy/resume",
			`{"command_only":true,"from_ordinal":1,"fork_session":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched)
		promptPath := findSingleMessagePointPrompt(t, "sess-remote-copy", 1)
		assertMessagePointCommandForRuntime(t, resp.Command, promptPath)
		t.Cleanup(func() { _ = os.Remove(promptPath) })
	})

	t.Run("whole session remote launch rejects before local launch", func(t *testing.T) {
		dir := tempDirWithRetryCleanup(t)
		dbPath := filepath.Join(dir, "test.db")
		database := dbtest.OpenTestDBAt(t, dbPath)
		store := failingResumeModelCountsStore{
			readOnlyTestStore{Store: database},
		}
		cfg := config.Config{
			Host:         "127.0.0.1",
			Port:         0,
			DataDir:      dir,
			DBPath:       dbPath,
			WriteTimeout: 30 * time.Second,
		}
		srv := server.New(cfg, store, nil)
		te := &testEnv{
			srv:         srv,
			handler:     wrapTestHandler(cfg, srv.Handler()),
			db:          database,
			engine:      nil,
			broadcaster: nil,
			dataDir:     dir,
		}
		te.seedSession(t, "sess-remote-launch", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})

		w := te.post(t,
			"/api/v1/sessions/sess-remote-launch/resume",
			`{}`,
		)
		assertStatus(t, w, http.StatusNotImplemented)
	})

	t.Run("whole session command only works in read only mode", func(t *testing.T) {
		te := setupPGMode(t)
		te.seedSession(t, "sess-remote-command", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "sess-remote-command", 3, func(i int, m *db.Message) {
			if i == 1 {
				m.Model = "claude sonnet"
			}
		})

		w := te.post(t,
			"/api/v1/sessions/sess-remote-command/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
			Cwd      string `json:"cwd"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched)
		assert.Contains(
			t,
			resp.Command,
			"claude --resume sess-remote-command --model 'claude sonnet'",
		)
		assertSamePath(t, "cwd", resp.Cwd, projectDir)
	})

	t.Run("whole session command only uses compact model counts", func(t *testing.T) {
		dir := tempDirWithRetryCleanup(t)
		dbPath := filepath.Join(dir, "test.db")
		database := dbtest.OpenTestDBAt(t, dbPath)
		store := resumeCountsOnlyStore{
			readOnlyTestStore{Store: database},
		}
		cfg := config.Config{
			Host:         "127.0.0.1",
			Port:         0,
			DataDir:      dir,
			DBPath:       dbPath,
			WriteTimeout: 30 * time.Second,
		}
		srv := server.New(cfg, store, nil)
		te := &testEnv{
			srv:         srv,
			handler:     wrapTestHandler(cfg, srv.Handler()),
			db:          database,
			engine:      nil,
			broadcaster: nil,
			dataDir:     dir,
		}

		te.seedSession(t, "sess-remote-compact", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		te.seedMessages(t, "sess-remote-compact", 3, func(i int, m *db.Message) {
			if i == 1 {
				m.Model = "claude sonnet"
			}
		})

		w := te.post(t,
			"/api/v1/sessions/sess-remote-compact/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.False(t, resp.Launched)
		assert.Contains(
			t,
			resp.Command,
			"claude --resume sess-remote-compact --model 'claude sonnet'",
		)
	})

	t.Run("whole session command only reports model lookup failure", func(t *testing.T) {
		dir := tempDirWithRetryCleanup(t)
		dbPath := filepath.Join(dir, "test.db")
		database := dbtest.OpenTestDBAt(t, dbPath)
		store := failingResumeModelCountsStore{
			readOnlyTestStore{Store: database},
		}
		cfg := config.Config{
			Host:         "127.0.0.1",
			Port:         0,
			DataDir:      dir,
			DBPath:       dbPath,
			WriteTimeout: 30 * time.Second,
		}
		srv := server.New(cfg, store, nil)
		te := &testEnv{
			srv:         srv,
			handler:     wrapTestHandler(cfg, srv.Handler()),
			db:          database,
			engine:      nil,
			broadcaster: nil,
			dataDir:     dir,
		}

		te.seedSession(t, "sess-remote-error", projectDir, 3, func(s *db.Session) {
			s.Agent = "claude"
		})

		w := te.post(t,
			"/api/v1/sessions/sess-remote-error/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusInternalServerError)
	})

	t.Run("deleted session rejected", func(t *testing.T) {
		te.seedSession(t, "del-1", "/tmp", 3, func(s *db.Session) {
			s.Agent = "claude"
		})
		require.NoError(t, te.db.SoftDeleteSession(t.Context(), "del-1"))
		w := te.post(t,
			"/api/v1/sessions/del-1/resume",
			`{"command_only":true}`,
		)
		assertStatus(t, w, http.StatusNotFound)
	})
}

type resumeTestResponse struct {
	Command string `json:"command"`
}

func TestPrimaryResumeModel(t *testing.T) {
	te := setup(t)
	t.Run("alphabetical tie", func(t *testing.T) {
		te.seedSession(t, "model-selection", t.TempDir(), 5, func(s *db.Session) {
			s.Agent = "codex"
		})
		te.seedMessages(t, "model-selection", 5, func(i int, m *db.Message) {
			if i == 1 {
				m.Model = "mixed-model-tie-z"
			}
			if i == 3 {
				m.Model = "mixed-model-tie-a"
			}
		})
		w := te.post(t, "/api/v1/sessions/model-selection/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp resumeTestResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "codex resume model-selection -m mixed-model-tie-a", resp.Command)
	})

	t.Run("higher count ignores user-only models", func(t *testing.T) {
		te.seedSession(t, "model-selection-count", t.TempDir(), 5, func(s *db.Session) {
			s.Agent = "codex"
		})
		te.seedMessages(t, "model-selection-count", 5, func(i int, m *db.Message) {
			switch i {
			case 0:
				m.Role = "user"
				m.Model = "user-only-model"
			case 1, 3:
				m.Model = "later-model"
			case 4:
				m.Model = "earlier-model"
			}
		})
		w := te.post(t, "/api/v1/sessions/model-selection-count/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp resumeTestResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "codex resume model-selection-count -m later-model", resp.Command)
	})

	t.Run("UTF-16 tie parity", func(t *testing.T) {
		te.seedSession(t, "model-selection-utf16", t.TempDir(), 5, func(s *db.Session) {
			s.Agent = "codex"
		})
		te.seedMessages(t, "model-selection-utf16", 5, func(i int, m *db.Message) {
			switch i {
			case 1:
				m.Model = "\uE000"
			case 3:
				m.Model = "\U00010000"
			}
		})
		w := te.post(t, "/api/v1/sessions/model-selection-utf16/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp resumeTestResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "codex resume model-selection-utf16 -m '𐀀'", resp.Command)
	})

	t.Run("synthetic-only histories omit model pin", func(t *testing.T) {
		te.seedSession(t, "model-selection-synthetic", t.TempDir(), 5, func(s *db.Session) {
			s.Agent = "codex"
		})
		te.seedMessages(t, "model-selection-synthetic", 5, func(i int, m *db.Message) {
			if i == 1 || i == 3 {
				m.Model = "<synthetic>"
			}
		})
		w := te.post(t, "/api/v1/sessions/model-selection-synthetic/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp resumeTestResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "codex resume model-selection-synthetic", resp.Command)
	})

	t.Run("synthetic models lose to real models", func(t *testing.T) {
		te.seedSession(t, "model-selection-real", t.TempDir(), 5, func(s *db.Session) {
			s.Agent = "codex"
		})
		te.seedMessages(t, "model-selection-real", 5, func(i int, m *db.Message) {
			switch i {
			case 1, 3:
				m.Model = "<synthetic>"
			case 2:
				m.Role = "assistant"
				m.Model = "real-model"
			}
		})
		w := te.post(t, "/api/v1/sessions/model-selection-real/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp resumeTestResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "codex resume model-selection-real -m real-model", resp.Command)
	})
}

func TestResumeRemoteCwd(t *testing.T) {
	for _, tc := range []struct{ agent, command string }{
		{"claude", "claude --resume abc-123"},
		{"kiro", "kiro-cli chat --resume-id abc-123"},
		{"cursor", "cursor agent --resume abc-123"},
		{"codex", "codex resume abc-123"},
		{"copilot", "copilot --resume=abc-123"},
		{"gemini", "gemini --resume abc-123"},
		{"opencode", "opencode --session abc-123"},
		{"amp", "amp --resume abc-123"},
	} {
		for _, cwd := range []string{"", "/home/user/project", "/remote/project dir", `C:\remote\project`} {
			t.Run(tc.agent+"/"+cwd, func(t *testing.T) {
				te := setup(t)
				localDir := t.TempDir()
				file := filepath.Join(t.TempDir(), "session.jsonl")
				pathJSON, err := json.Marshal(localDir)
				require.NoError(t, err)
				// Conflicting local transcript paths must never influence remote output.
				content := `{"cwd":` + string(pathJSON) + `,"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"working_directory":` + string(pathJSON) + `}}]}}`
				require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
				id := "devbox1~" + tc.agent + ":abc-123"
				te.seedSession(t, id, localDir, 1, func(s *db.Session) {
					s.Agent = tc.agent
					s.Cwd = cwd
					s.FilePath = &file
				})
				w := te.post(t, "/api/v1/sessions/"+id+"/resume", `{"command_only":true,"opener_id":"missing-terminal"}`)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				var resp struct {
					Launched bool   `json:"launched"`
					Command  string `json:"command"`
					Cwd      string `json:"cwd"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				want := tc.command
				if cwd != "" && (tc.agent == "claude" || tc.agent == "gemini" || tc.agent == "kiro") {
					want = resumeInDir(cwd, want)
				}
				assert.Equal(t, want, resp.Command)
				assert.Equal(t, cwd, resp.Cwd)
				assert.False(t, resp.Launched)
			})
		}
	}
}

func TestGetSessionDirectory(t *testing.T) {
	te := setup(t)

	t.Run("removed_absolute_paths", func(t *testing.T) {
		type testCase struct {
			name    string
			id      string
			project string
			setup   func(*db.Session)
			want    string
		}

		removedChild := func(t *testing.T, name string) string {
			t.Helper()
			parent := t.TempDir()
			path := filepath.Join(parent, name)
			require.NoError(t, os.Mkdir(path, 0o755))
			require.NoError(t, os.Remove(path))
			return path
		}

		embeddedPath := removedChild(t, "embedded path")
		embeddedLater := t.TempDir()
		embeddedSource := filepath.Join(t.TempDir(), "session.jsonl")
		embeddedJSON, err := json.Marshal(embeddedPath)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(
			embeddedSource,
			[]byte(`{"cwd":`+string(embeddedJSON)+"}\n"),
			0o600,
		))

		cachedPath := removedChild(t, "cached path")
		cachedLater := t.TempDir()
		projectPath := removedChild(t, "project path")

		cases := []testCase{
			{
				name:    "embedded_cwd",
				id:      "dir-removed-embedded",
				project: embeddedLater,
				setup: func(s *db.Session) {
					s.FilePath = &embeddedSource
				},
				want: embeddedPath,
			},
			{
				name:    "cached_cwd",
				id:      "dir-removed-cached",
				project: cachedLater,
				setup: func(s *db.Session) {
					s.Cwd = cachedPath
				},
				want: cachedPath,
			},
			{
				name:    "project",
				id:      "dir-removed-project",
				project: projectPath,
				want:    projectPath,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var opts []func(*db.Session)
				if tc.setup != nil {
					opts = append(opts, tc.setup)
				}
				te.seedSession(t, tc.id, tc.project, 1, opts...)
				w := te.get(t, "/api/v1/sessions/"+tc.id+"/directory")
				assertStatus(t, w, http.StatusOK)
				var resp struct {
					Path string `json:"path"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				t.Logf("status=%d path=%q want=%q", w.Code, resp.Path, tc.want)
				assert.Equal(t, tc.want, resp.Path)
			})
		}
	})

	t.Run("candidate_order", func(t *testing.T) {
		embeddedDir := t.TempDir()
		cachedDir := t.TempDir()
		projectDir := t.TempDir()
		sessionFile := filepath.Join(t.TempDir(), "session.jsonl")
		embeddedJSON, err := json.Marshal(embeddedDir)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(
			sessionFile,
			[]byte(`{"cwd":`+string(embeddedJSON)+"}\n"),
			0o600,
		))
		te.seedSession(t, "dir-order-embedded", projectDir, 1, func(s *db.Session) {
			s.Cwd = cachedDir
			s.FilePath = &sessionFile
		})
		w := te.get(t, "/api/v1/sessions/dir-order-embedded/directory")
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Path string `json:"path"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		t.Logf("embedded precedence status=%d path=%q", w.Code, resp.Path)
		assert.Equal(t, embeddedDir, resp.Path)

		cursorWorkspace := filepath.Join(t.TempDir(), "workspace-root", "cursor-project")
		cursorFallback := t.TempDir()
		removedCursorCwd := filepath.Join(t.TempDir(), "removed-cwd")
		require.NoError(t, os.Mkdir(removedCursorCwd, 0o755))
		require.NoError(t, os.Remove(removedCursorCwd))
		cursorClean := filepath.Clean(cursorWorkspace)
		cursorTokens := []string{}
		if volume := filepath.VolumeName(cursorClean); volume != "" {
			cursorTokens = append(cursorTokens, strings.TrimSuffix(volume, ":"))
			cursorClean = strings.TrimPrefix(cursorClean, volume)
		}
		for part := range strings.SplitSeq(cursorClean, string(filepath.Separator)) {
			if part == "" {
				continue
			}
			cursorTokens = append(cursorTokens, strings.FieldsFunc(part, func(r rune) bool {
				return r == '-' || r == '.' || r == '_'
			})...)
		}
		cursorEncoded := strings.Join(cursorTokens, "-")
		cursorTranscript := filepath.Join(
			t.TempDir(), ".cursor", "projects",
			cursorEncoded,
			"agent-transcripts", "cursor-order", "cursor-order.jsonl",
		)
		require.NoError(t, os.MkdirAll(filepath.Dir(cursorTranscript), 0o755))
		require.NoError(t, os.MkdirAll(cursorWorkspace, 0o755))
		require.NoError(t, os.WriteFile(cursorTranscript, []byte("{}\n"), 0o600))
		te.seedSession(t, "dir-order-cursor", cursorFallback, 1, func(s *db.Session) {
			s.Agent = "cursor"
			s.Cwd = removedCursorCwd
			s.FilePath = &cursorTranscript
		})
		w = te.get(t, "/api/v1/sessions/dir-order-cursor/directory")
		assertStatus(t, w, http.StatusOK)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		t.Logf("cursor precedence status=%d path=%q", w.Code, resp.Path)
		assert.Equal(t, removedCursorCwd, resp.Path)

		te.seedSession(t, "dir-order-cursor-workspace", cursorFallback, 1, func(s *db.Session) {
			s.Agent = "cursor"
			s.FilePath = &cursorTranscript
		})
		w = te.get(t, "/api/v1/sessions/dir-order-cursor-workspace/directory")
		assertStatus(t, w, http.StatusOK)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		t.Logf("cursor workspace status=%d path=%q", w.Code, resp.Path)
		assertSamePath(t, "path", resp.Path, cursorWorkspace)
	})

	t.Run("relative_metadata_falls_back", func(t *testing.T) {
		projectDir := t.TempDir()
		relativeSource := filepath.Join(t.TempDir(), "relative.jsonl")
		relativeJSON, err := json.Marshal(filepath.Join("relative", "cwd"))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(
			relativeSource,
			[]byte(`{"cwd":`+string(relativeJSON)+"}\n"),
			0o600,
		))

		cases := []struct {
			name  string
			id    string
			setup func(*db.Session)
		}{
			{
				name: "relative_embedded_cwd",
				id:   "dir-relative-embedded",
				setup: func(s *db.Session) {
					s.FilePath = &relativeSource
				},
			},
			{
				name: "nested_relative_cached_cwd",
				id:   "dir-relative-cached",
				setup: func(s *db.Session) {
					s.Cwd = filepath.Join("nested", "relative")
				},
			},
			{
				name: "empty_metadata",
				id:   "dir-relative-empty",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var opts []func(*db.Session)
				if tc.setup != nil {
					opts = append(opts, tc.setup)
				}
				te.seedSession(t, tc.id, projectDir, 1, opts...)
				w := te.get(t, "/api/v1/sessions/"+tc.id+"/directory")
				assertStatus(t, w, http.StatusOK)
				var resp struct {
					Path string `json:"path"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				t.Logf("status=%d path=%q want=%q", w.Code, resp.Path, projectDir)
				assert.Equal(t, projectDir, resp.Path)
			})
		}

		te.seedSession(t, "dir-relative-label", "project-label", 1, func(s *db.Session) {
			s.Cwd = "relative/cwd"
		})
		w := te.get(t, "/api/v1/sessions/dir-relative-label/directory")
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Path string `json:"path"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		t.Logf("label fallback status=%d path=%q", w.Code, resp.Path)
		assert.Empty(t, resp.Path)
	})

	t.Run("absolute_file_path", func(t *testing.T) {
		recordedFile := filepath.Join(t.TempDir(), "recorded.txt")
		require.NoError(t, os.WriteFile(recordedFile, []byte("synthetic"), 0o600))
		projectDir := t.TempDir()
		te.seedSession(t, "dir-regular-file", projectDir, 1, func(s *db.Session) {
			s.Cwd = recordedFile
		})
		w := te.get(t, "/api/v1/sessions/dir-regular-file/directory")
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Path string `json:"path"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		t.Logf("status=%d path=%q want=%q", w.Code, resp.Path, recordedFile)
		assert.Equal(t, recordedFile, resp.Path)
	})

	t.Run("stored_cwd_fallback", func(t *testing.T) {
		cachedDir := t.TempDir()
		missingSource := filepath.Join(t.TempDir(), "missing.jsonl")
		virtualPath := filepath.Join(t.TempDir(), "data.sqlite3") + "#sqlite-session"

		hashRoot := filepath.Join(t.TempDir(), "project#dev")
		hashCwd := filepath.Join(hashRoot, "workspace")
		hashSource := filepath.Join(hashRoot, "session.jsonl")
		require.NoError(t, os.MkdirAll(hashCwd, 0o755))
		hashJSON, err := json.Marshal(hashCwd)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(
			hashSource,
			[]byte(`{"cwd":`+string(hashJSON)+"}\n"),
			0o600,
		))

		cases := []struct {
			name          string
			id            string
			setup         func(*db.Session)
			sourceMissing bool
			want          string
		}{
			{
				name:          "source_missing",
				id:            "dir-cached-source-missing",
				sourceMissing: true,
				setup: func(s *db.Session) {
					s.Cwd = cachedDir
					s.FilePath = &missingSource
				},
				want: cachedDir,
			},
			{
				name: "missing_source",
				id:   "dir-cached-missing-source",
				setup: func(s *db.Session) {
					s.Cwd = cachedDir
					s.FilePath = &missingSource
				},
				want: cachedDir,
			},
			{
				name: "virtual_source",
				id:   "dir-cached-virtual-source",
				setup: func(s *db.Session) {
					s.Cwd = cachedDir
					s.FilePath = &virtualPath
				},
				want: cachedDir,
			},
			{
				name: "real_hash_filename",
				id:   "dir-hash-source",
				setup: func(s *db.Session) {
					s.Cwd = t.TempDir()
					s.FilePath = &hashSource
				},
				want: hashCwd,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				te.seedSession(t, tc.id, t.TempDir(), 1, tc.setup)
				if tc.sourceMissing {
					require.NoError(t, te.db.BaselineActiveSessionSourcePaths(
						t.Context(), "test", []db.SessionSourcePath{{
							Agent: "claude", FilePath: missingSource,
						}},
					))
					changed, err := te.db.MarkSessionSourceMissing(
						t.Context(), "test", "claude", tc.id, missingSource,
					)
					require.NoError(t, err)
					assert.True(t, changed)
				}
				before, err := te.db.GetSessionFull(t.Context(), tc.id)
				require.NoError(t, err)
				require.NotNil(t, before)

				w := te.get(t, "/api/v1/sessions/"+tc.id+"/directory")
				assertStatus(t, w, http.StatusOK)
				var resp struct {
					Path string `json:"path"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				t.Logf("status=%d path=%q want=%q", w.Code, resp.Path, tc.want)
				assert.Equal(t, tc.want, resp.Path)

				after, err := te.db.GetSessionFull(t.Context(), tc.id)
				require.NoError(t, err)
				require.NotNil(t, after)
				assert.Equal(t, before.Cwd, after.Cwd)
				assert.Equal(t, before.Project, after.Project)
				assert.Equal(t, before.FilePath, after.FilePath)
				assert.Equal(t, before.SourceMissingAt, after.SourceMissingAt)
				assert.Equal(t, before.DeletedAt, after.DeletedAt)
			})
		}
	})

	t.Run("not found", func(t *testing.T) {
		w := te.get(t, "/api/v1/sessions/nonexistent/directory")
		assertStatus(t, w, http.StatusNotFound)
	})

	t.Run("cursor directory returns workspace root", func(t *testing.T) {
		projectDir := t.TempDir()
		runDir := filepath.Join(projectDir, "frontend")
		require.NoError(t, os.MkdirAll(runDir, 0o755))
		runDirJSON := stringutil.QuoteJSON(runDir)
		sessionFile := filepath.Join(t.TempDir(), "cursor.jsonl")
		content := `{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"pwd","working_directory":` +
			runDirJSON + `}}]}}` + "\n"
		require.NoError(t, os.WriteFile(sessionFile, []byte(content), 0o644))
		te.seedSession(t, "dir-cursor", projectDir, 3, func(s *db.Session) {
			s.Agent = "cursor"
			s.FilePath = &sessionFile
		})

		w := te.get(t, "/api/v1/sessions/dir-cursor/directory")
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Path string `json:"path"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assertSamePath(t, "path", resp.Path, projectDir)
	})

	t.Run("lookup_boundaries", func(t *testing.T) {
		te.seedSession(t, "dir-trashed", t.TempDir(), 1)
		require.NoError(t, te.db.SoftDeleteSession(t.Context(), "dir-trashed"))
		w := te.get(t, "/api/v1/sessions/dir-trashed/directory")
		t.Logf("trashed status=%d body=%s", w.Code, w.Body.String())
		assertStatus(t, w, http.StatusNotFound)
		assert.Contains(t, w.Body.String(), "session not found")

		readOnly := setupPGMode(t)
		readOnly.seedSession(t, "dir-read-only", t.TempDir(), 1)
		w = readOnly.get(t, "/api/v1/sessions/dir-read-only/directory")
		t.Logf("read-only status=%d body=%s", w.Code, w.Body.String())
		assertStatus(t, w, http.StatusNotImplemented)
		assert.Contains(t, w.Body.String(), "not available in remote mode")
	})
}

func TestOpenSessionDirectoryValidation(t *testing.T) {
	te := setup(t)

	t.Run("unusable_candidates", func(t *testing.T) {
		removedParent := t.TempDir()
		removedDir := filepath.Join(removedParent, "removed")
		require.NoError(t, os.Mkdir(removedDir, 0o755))
		require.NoError(t, os.Remove(removedDir))

		embeddedSource := filepath.Join(t.TempDir(), "embedded.jsonl")
		embeddedJSON, err := json.Marshal(removedDir)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(
			embeddedSource,
			[]byte(`{"cwd":`+string(embeddedJSON)+"}\n"),
			0o600,
		))

		recordedFile := filepath.Join(t.TempDir(), "recorded.txt")
		require.NoError(t, os.WriteFile(recordedFile, []byte("synthetic"), 0o600))

		cases := []struct {
			name  string
			id    string
			setup func(*db.Session)
		}{
			{
				name: "removed_directory",
				id:   "open-removed-directory",
				setup: func(s *db.Session) {
					s.FilePath = &embeddedSource
					s.Project = "relative-project"
				},
			},
			{
				name: "regular_file",
				id:   "open-regular-file",
				setup: func(s *db.Session) {
					s.Cwd = recordedFile
					s.Project = "relative-project"
				},
			},
			{
				name: "relative_only",
				id:   "open-relative-only",
				setup: func(s *db.Session) {
					s.Cwd = filepath.Join("relative", "cwd")
					s.Project = "relative-project"
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				te.seedSession(t, tc.id, "relative-project", 1, func(s *db.Session) {
					s.Agent = "claude"
					tc.setup(s)
				})
				w := te.post(t, "/api/v1/sessions/"+tc.id+"/open",
					`{"opener_id":"__agentsview_missing_opener__"}`)
				t.Logf("status=%d body=%s", w.Code, w.Body.String())
				assertStatus(t, w, http.StatusBadRequest)
				assert.Contains(t, w.Body.String(), "session has no project directory")
			})
		}
	})

	t.Run("existing_fallback", func(t *testing.T) {
		removedParent := t.TempDir()
		removedDir := filepath.Join(removedParent, "removed")
		require.NoError(t, os.Mkdir(removedDir, 0o755))
		require.NoError(t, os.Remove(removedDir))
		embeddedSource := filepath.Join(t.TempDir(), "embedded.jsonl")
		embeddedJSON, err := json.Marshal(removedDir)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(
			embeddedSource,
			[]byte(`{"cwd":`+string(embeddedJSON)+"}\n"),
			0o600,
		))

		cachedDir := t.TempDir()
		projectDir := t.TempDir()
		cases := []struct {
			name  string
			id    string
			setup func(*db.Session)
		}{
			{
				name: "cached_directory",
				id:   "open-existing-cached",
				setup: func(s *db.Session) {
					s.FilePath = &embeddedSource
					s.Cwd = cachedDir
				},
			},
			{
				name: "project_directory",
				id:   "open-existing-project",
				setup: func(s *db.Session) {
					s.FilePath = &embeddedSource
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				te.seedSession(t, tc.id, projectDir, 1, func(s *db.Session) {
					s.Agent = "claude"
					tc.setup(s)
				})
				w := te.post(t, "/api/v1/sessions/"+tc.id+"/open",
					`{"opener_id":"__agentsview_missing_opener__"}`)
				t.Logf("status=%d body=%s", w.Code, w.Body.String())
				assertStatus(t, w, http.StatusBadRequest)
				assert.Contains(t, w.Body.String(), "opener")
				assert.NotContains(t, w.Body.String(), "session has no project directory")
			})
		}
	})

	t.Run("lookup_boundaries", func(t *testing.T) {
		readOnly := setupPGMode(t)
		readOnly.seedSession(t, "open-read-only", t.TempDir(), 1)
		w := readOnly.post(t, "/api/v1/sessions/open-read-only/open",
			`{"opener_id":"__agentsview_missing_opener__"}`)
		t.Logf("read-only status=%d body=%s", w.Code, w.Body.String())
		assertStatus(t, w, http.StatusNotImplemented)
		assert.Contains(t, w.Body.String(), "not available in remote mode")

		te.seedSession(t, "open-trashed", t.TempDir(), 1)
		require.NoError(t, te.db.SoftDeleteSession(t.Context(), "open-trashed"))
		w = te.post(t, "/api/v1/sessions/open-trashed/open",
			`{"opener_id":"__agentsview_missing_opener__"}`)
		t.Logf("trashed status=%d body=%s", w.Code, w.Body.String())
		assertStatus(t, w, http.StatusNotFound)
		assert.Contains(t, w.Body.String(), "session not found")
	})
}

func TestResumeSessionDirectoryValidation(t *testing.T) {
	te := setup(t)

	t.Run("unusable_candidates", func(t *testing.T) {
		removedParent := t.TempDir()
		removedDir := filepath.Join(removedParent, "removed")
		require.NoError(t, os.Mkdir(removedDir, 0o755))
		require.NoError(t, os.Remove(removedDir))
		recordedFile := filepath.Join(t.TempDir(), "recorded.txt")
		require.NoError(t, os.WriteFile(recordedFile, []byte("synthetic"), 0o600))

		cases := []struct {
			name string
			id   string
			cwd  string
		}{
			{name: "removed_directory", id: "resume-removed", cwd: removedDir},
			{name: "regular_file", id: "resume-regular-file", cwd: recordedFile},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				te.seedSession(t, tc.id, "relative-project", 1, func(s *db.Session) {
					s.Agent = "claude"
					s.Cwd = tc.cwd
				})
				w := te.post(t, "/api/v1/sessions/"+tc.id+"/resume",
					`{"command_only":true}`)
				assertStatus(t, w, http.StatusOK)
				var resp struct {
					Launched bool   `json:"launched"`
					Command  string `json:"command"`
					Cwd      string `json:"cwd"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				t.Logf("status=%d cwd=%q command=%q", w.Code, resp.Cwd, resp.Command)
				assert.False(t, resp.Launched)
				assert.Empty(t, resp.Cwd)
				assert.Equal(t, "claude --resume "+tc.id, resp.Command)
				assert.NotContains(t, resp.Command, "cd ")
			})
		}
	})

	t.Run("existing_fallback", func(t *testing.T) {
		removedParent := t.TempDir()
		removedDir := filepath.Join(removedParent, "removed")
		require.NoError(t, os.Mkdir(removedDir, 0o755))
		require.NoError(t, os.Remove(removedDir))
		projectDir := t.TempDir()
		te.seedSession(t, "resume-existing-fallback", projectDir, 1, func(s *db.Session) {
			s.Agent = "claude"
			s.Cwd = removedDir
		})
		w := te.post(t, "/api/v1/sessions/resume-existing-fallback/resume",
			`{"command_only":true}`)
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Launched bool   `json:"launched"`
			Command  string `json:"command"`
			Cwd      string `json:"cwd"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		t.Logf("status=%d cwd=%q command=%q", w.Code, resp.Cwd, resp.Command)
		assert.False(t, resp.Launched)
		assert.Equal(t, projectDir, resp.Cwd)
		assert.Equal(t, resumeInDir(projectDir, "claude --resume resume-existing-fallback"), resp.Command)
	})
}

func TestListOpeners(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/v1/openers")
	assertStatus(t, w, http.StatusOK)

	var resp struct {
		Openers []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Kind string `json:"kind"`
			Bin  string `json:"bin"`
		} `json:"openers"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	// The response should always be an array (possibly empty),
	// never null.
	assert.NotNil(t, resp.Openers, "openers should be [] not null")
}

func TestGetTerminalConfig(t *testing.T) {
	te := setup(t)

	t.Run("default config", func(t *testing.T) {
		w := te.get(t, "/api/v1/config/terminal")
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Mode string `json:"mode"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "auto", resp.Mode)
	})

	t.Run("set and get", func(t *testing.T) {
		w := te.post(t,
			"/api/v1/config/terminal",
			`{"mode":"clipboard"}`,
		)
		assertStatus(t, w, http.StatusOK)

		w = te.get(t, "/api/v1/config/terminal")
		assertStatus(t, w, http.StatusOK)
		var resp struct {
			Mode string `json:"mode"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, "clipboard", resp.Mode)
	})

	t.Run("invalid mode", func(t *testing.T) {
		w := te.post(t,
			"/api/v1/config/terminal",
			`{"mode":"invalid"}`,
		)
		assertStatus(t, w, http.StatusBadRequest)
	})

	t.Run("custom requires bin", func(t *testing.T) {
		w := te.post(t,
			"/api/v1/config/terminal",
			`{"mode":"custom","custom_bin":""}`,
		)
		assertStatus(t, w, http.StatusBadRequest)
	})
}

func TestSetTerminalConfigExpandsHomeBeforeImmediateResume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	binDir := filepath.Join(home, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(binDir, "test-terminal"),
		[]byte("#!/bin/sh\nexit 0\n"),
		0o755,
	))

	te := setup(t)
	projectDir := t.TempDir()
	te.seedSession(t, "live-terminal-config", projectDir, 1, func(s *db.Session) {
		s.Agent = "claude"
	})

	w := te.post(t,
		"/api/v1/config/terminal",
		`{"mode":"custom","custom_bin":"~/bin/test-terminal"}`,
	)
	assertStatus(t, w, http.StatusOK)

	w = te.post(t, "/api/v1/sessions/live-terminal-config/resume", `{}`)
	assertStatus(t, w, http.StatusOK)
	var resp struct {
		Launched bool   `json:"launched"`
		Terminal string `json:"terminal"`
		Error    string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.True(t, resp.Launched)
	assert.Equal(t, "test-terminal", resp.Terminal)
	assert.Empty(t, resp.Error)
}

func TestResumeTerminalSurvivesRequestCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test fixture uses a POSIX executable script")
	}
	home := t.TempDir()
	started := filepath.Join(home, "started")
	completed := filepath.Join(home, "completed")
	release := filepath.Join(home, "release")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("RESUME_STARTED", started)
	t.Setenv("RESUME_COMPLETED", completed)
	t.Setenv("RESUME_RELEASE", release)
	binDir := filepath.Join(home, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	require.NoError(t, exec.CommandContext(t.Context(), "mkfifo", release).Run())
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "test-terminal"),
		[]byte("#!/bin/sh\nprintf started > \"$RESUME_STARTED\"\nIFS= read -r _ < \"$RESUME_RELEASE\"\nprintf completed > \"$RESUME_COMPLETED\"\n"), 0o755))
	releaseFile, err := os.OpenFile(release, os.O_RDWR, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = releaseFile.WriteString("\n")
		_ = releaseFile.Close()
	})

	te := setup(t)
	projectDir := t.TempDir()
	te.seedSession(t, "cancelled-resume", projectDir, 1, func(s *db.Session) {
		s.Agent = "claude"
	})
	w := te.post(t, "/api/v1/config/terminal",
		`{"mode":"custom","custom_bin":"~/bin/test-terminal"}`)
	assertStatus(t, w, http.StatusOK)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost,
		"/api/v1/sessions/cancelled-resume/resume", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:0")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		te.handler.ServeHTTP(response, req)
		close(done)
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, time.Second, 5*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		require.FailNow(t, "resume request did not return")
	}
	// Cancellation can interrupt the HTTP response; check the terminal itself.
	assert.NoFileExists(t, completed)
	_, err = releaseFile.WriteString("release\n")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := os.Stat(completed)
		return err == nil
	}, time.Second, 5*time.Millisecond)
}

// resumeInDir is the copied command for an apostrophe-free POSIX or drive dir.
func resumeInDir(dir, cmd string) string {
	if len(dir) > 1 && dir[1] == ':' {
		return "Set-Location -LiteralPath '" + dir + "' -ErrorAction Stop; " + cmd
	}
	return "cd '" + dir + "' && " + cmd
}

func TestResumeGeminiSubagent(t *testing.T) {
	te := setup(t)
	te.seedSession(t, "gemini:worker", "atlas", 1, func(s *db.Session) {
		s.Agent = "gemini"
		s.RelationshipType = "subagent"
	})
	w := te.post(t, "/api/v1/sessions/gemini:worker/resume", `{"command_only":true}`)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "Gemini subagents")
}

func TestResumeClaudeSubagent(t *testing.T) {
	t.Parallel()
	te := setup(t)
	parent := "root"
	aliased := "agent-one~" + strings.Repeat("a", 64)
	for _, id := range []string{"agent-first", aliased} {
		te.seedSession(t, id, "project", 1, func(s *db.Session) {
			s.Agent = "claude"
			s.ParentSessionID = &parent
			s.RelationshipType = "subagent"
		})
	}
	assertRefused := func(id string) {
		w := te.post(t, "/api/v1/sessions/"+id+"/resume", `{"command_only":true}`)
		assertStatus(t, w, http.StatusBadRequest)
		assert.Contains(t, w.Body.String(), "Claude Code cannot resume a subagent")
	}
	assertRefused("agent-first")

	cfg := config.Config{Host: "127.0.0.1", DataDir: te.dataDir, WriteTimeout: 30 * time.Second}
	srv := server.New(cfg, memberIdentityStore{readOnlyTestStore{Store: te.db}}, nil)
	te.handler = wrapTestHandler(cfg, srv.Handler())
	assertRefused(aliased)
}
