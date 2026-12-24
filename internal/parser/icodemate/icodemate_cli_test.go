package icodemate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestIcodemateCLITitlePriority(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	content := strings.Join([]string{
		testkit.ClaudeMetadataLine(map[string]any{"type": "user", "uuid": "u1", "message": map[string]any{"content": "CLI question"}}),
		testkit.ClaudeMetadataLine(map[string]any{"type": "ai-title", "aiTitle": "Generated CLI title"}),
		testkit.ClaudeMetadataLine(map[string]any{"type": "custom-title", "customTitle": "Custom CLI title"}),
		testkit.ClaudeMetadataLine(map[string]any{"type": "user", "sessionName": "Session CLI title"}),
		testkit.ClaudeMetadataLine(map[string]any{"type": "system", "content": "<command-name>/rename</command-name><command-args>Renamed CLI title</command-args>"}),
		testkit.ClaudeMetadataLine(map[string]any{"type": "assistant", "uuid": "a1", "parentUuid": "u1", "message": map[string]any{"content": []map[string]any{{"type": "text", "text": "CLI answer"}}}}),
	}, "\n") + "\n"
	testkit.WriteSourceFile(t, path, content)
	results, excluded, err := parseIcodemateCLISession(t.Context(), path, "project", "devbox", nil)
	require.NoError(t, err)
	assert.Empty(t, excluded)
	require.Len(t, results, 1)
	assert.Equal(t, "icodemate:session", results[0].Session.ID)
	assert.Equal(t, "Custom CLI title", results[0].Session.SessionName)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "CLI question", results[0].Messages[0].Content)
	assert.Equal(t, "CLI answer", results[0].Messages[1].Content)
}

// TestIcodemateCLIDiscoverParseAndFindSource builds a Claude-format projects
// transcript under an IcodeMate CLI root and asserts the CLI source set
// discovers it, parses it onto the icodemate agent with the icodemate: ID
// prefix, and resolves it back through FindSource.
func TestIcodemateCLIDiscoverParseAndFindSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "my-project")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	repo := filepath.Join(t.TempDir(), "canonical-project")
	cwd := filepath.Join(repo, "internal", "parser")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(cwd, 0o755))

	path := filepath.Join(projectDir, "session-cli.jsonl")
	content := strings.Join([]string{
		testkit.ClaudeMetadataLine(map[string]any{
			"type": "user", "timestamp": testkit.TimeEarly, "uuid": "u1", "parentUuid": "",
			"cwd": cwd, "gitBranch": "main",
			"message": map[string]any{"role": "user", "content": "hello cli"},
		}),
		testkit.ClaudeMetadataLine(map[string]any{
			"type": "assistant", "timestamp": testkit.TimeEarlyS1, "uuid": "u2", "parentUuid": "u1",
			"message": map[string]any{
				"role": "assistant", "stop_reason": "end_turn",
				"usage": map[string]any{
					"input_tokens":                12,
					"cache_creation_input_tokens": 3,
					"cache_read_input_tokens":     2,
					"output_tokens":               7,
				},
				"content": []map[string]any{{"type": "text", "text": "cli reply"}},
			},
		}),
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, path, discovered[0].Key)
	assert.Equal(t, "my-project", discovered[0].ProjectHint)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "icodemate:session-cli",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, path, found.Key)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      discovered[0],
		Fingerprint: parser.SourceFingerprint{Hash: "hash-cli"},
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.True(t, outcome.ForceReplace)
	require.Len(t, outcome.Results, 1)

	sess := outcome.Results[0].Result.Session
	msgs := outcome.Results[0].Result.Messages
	assert.Equal(t, parser.AgentIcodemate, sess.Agent)
	assert.Equal(t, "icodemate:session-cli", sess.ID)
	assert.Equal(t, "devbox", sess.Machine)
	assert.Equal(t, "canonical_project", sess.Project)
	assert.Equal(t, cwd, sess.Cwd)
	assert.Equal(t, "main", sess.GitBranch)
	assert.Equal(t, "hello cli", sess.FirstMessage)
	assert.Equal(t, "hash-cli", sess.File.Hash)
	require.Len(t, msgs, 2)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	assert.Equal(t, 7, msgs[1].OutputTokens)
	assert.Equal(t, 17, msgs[1].ContextTokens)
}

func TestParseIcodemateCLIStreamingSnapshots(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "streaming.jsonl")
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"hello"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"id":"msg_stream","content":[{"type":"text","text":"Work"}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:02Z","uuid":"a2","parentUuid":"a1","message":{"id":"msg_stream","content":[{"type":"text","text":"Working"}],"usage":{"input_tokens":1,"output_tokens":2}}}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:03Z","uuid":"a3","parentUuid":"a2","message":{"id":"msg_stream","content":[{"type":"text","text":"Working"}],"usage":{"input_tokens":1,"output_tokens":3}}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	results, excluded, err := parseIcodemateCLISession(
		t.Context(), path, "project", "devbox", nil,
	)
	require.NoError(t, err)
	assert.Empty(t, excluded)
	require.Len(t, results, 1)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "Working", results[0].Messages[1].Content)
	assert.Equal(t, 3, results[0].Messages[1].OutputTokens)
	assert.Equal(t, 3, results[0].Session.TotalOutputTokens)
}

func TestParseIcodemateCLISplitsDivergentBranches(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "fork-session.jsonl")
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"root","message":{"content":"start"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"root","message":{"content":[{"type":"text","text":"main reply 1"}]}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":"main prompt 2"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:03Z","uuid":"u3","parentUuid":"u2","message":{"content":"main prompt 3"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:04Z","uuid":"u4","parentUuid":"u3","message":{"content":"main prompt 4"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:05Z","uuid":"u5","parentUuid":"u4","message":{"content":"main prompt 5"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:06Z","uuid":"fork","parentUuid":"root","message":{"content":[{"type":"text","text":"fork reply"}]}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	results, excluded, err := parseIcodemateCLISession(
		t.Context(), path, "project", "devbox", nil,
	)
	require.NoError(t, err)
	assert.Empty(t, excluded)
	require.Len(t, results, 2)

	assert.Equal(t, "icodemate:fork-session", results[0].Session.ID)
	assert.Equal(t, parser.AgentIcodemate, results[0].Session.Agent)
	for _, message := range results[0].Messages {
		assert.NotEqual(t, "fork reply", message.Content)
	}

	assert.Equal(t, "icodemate:fork-session-fork", results[1].Session.ID)
	assert.Equal(t, "icodemate:fork-session", results[1].Session.ParentSessionID)
	assert.Equal(t, parser.RelFork, results[1].Session.RelationshipType)
	require.Len(t, results[1].Messages, 1)
	assert.Equal(t, "fork reply", results[1].Messages[0].Content)
}

func TestParseIcodemateCLIResolvesPersistedToolResult(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionDir := filepath.Join(dir, "project", "parent-session")
	resultPath := filepath.Join(sessionDir, "tool-results", "output.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(resultPath), 0o755))
	fullOutput := "full output line 1\nfull output line 2\n"
	require.NoError(t, os.WriteFile(resultPath, []byte(fullOutput), 0o644))

	resultPathJSON, err := json.Marshal(resultPath)
	require.NoError(t, err)
	persistedContent, err := json.Marshal(
		"<persisted-output>\nOutput too large. Full output saved to: " +
			resultPath + "\n\nPreview:\npreview only\n</persisted-output>",
	)
	require.NoError(t, err)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + string(persistedContent) + `}]},"toolUseResult":{"persistedOutputPath":` + string(resultPathJSON) + `}}`,
	}, "\n") + "\n"
	sessionPath := filepath.Join(dir, "project", "parent-session.jsonl")
	require.NoError(t, os.WriteFile(sessionPath, []byte(content), 0o644))

	results, excluded, err := parseIcodemateCLISession(
		t.Context(), sessionPath, "project", "devbox", nil,
	)
	require.NoError(t, err)
	assert.Empty(t, excluded)
	require.Len(t, results, 1)
	require.Len(t, results[0].Messages, 3)
	require.Len(t, results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		results[0].Messages[2].ToolResults[0].DecodedContent(),
	)
}

// TestIcodemateProviderMergesOpenCodeAndCLIRoots exercises the hybrid
// provider over a single configured Roots list containing one OpenCode-format
// root (VSCode extension) and one Claude-format CLI root. Each family's
// session must be discovered and parsed through its own layout without
// cross-contamination, both relabeled onto the icodemate agent.
func TestIcodemateProviderMergesOpenCodeAndCLIRoots(t *testing.T) {
	t.Parallel()
	opencodeRoot := t.TempDir()
	sessionPath := filepath.Join(
		opencodeRoot, "storage", "session_diff", "global", "ses_vscode.json",
	)
	opencodefixture.WriteStorageFile(t, sessionPath, map[string]any{
		"id":        "ses_vscode",
		"parentID":  "",
		"directory": "/home/user/code/vscodeapp",
		"title":     "VSCode Session",
		"time":      map[string]any{"created": 1700000000000, "updated": 1700000060000},
	})
	opencodefixture.WriteStorageFile(t, filepath.Join(
		opencodeRoot, "storage", "message", "ses_vscode", "msg_1.json",
	), map[string]any{
		"id": "msg_1", "sessionID": "ses_vscode", "role": "user",
		"time": map[string]any{"created": 1700000000000},
	})
	opencodefixture.WriteStorageFile(t, filepath.Join(
		opencodeRoot, "storage", "part", "msg_1", "prt_1.json",
	), map[string]any{
		"id": "prt_1", "sessionID": "ses_vscode", "messageID": "msg_1",
		"type": "text", "text": "Hello from vscode",
		"time": map[string]any{"created": 1700000000000},
	})

	cliRoot := t.TempDir()
	projectDir := filepath.Join(cliRoot, "my-project")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	cliPath := filepath.Join(projectDir, "session-cli.jsonl")
	cliContent := strings.Join([]string{
		testkit.ClaudeMetadataLine(map[string]any{
			"type": "user", "timestamp": testkit.TimeEarly, "uuid": "cu1", "parentUuid": "",
			"message": map[string]any{"role": "user", "content": "hello cli"},
		}),
		testkit.ClaudeMetadataLine(map[string]any{
			"type": "assistant", "timestamp": testkit.TimeEarlyS1, "uuid": "cu2", "parentUuid": "cu1",
			"message": map[string]any{
				"role": "assistant", "stop_reason": "end_turn",
				"content": []map[string]any{{"type": "text", "text": "cli reply"}},
			},
		}),
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(cliPath, []byte(cliContent), 0o644))

	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{
		Roots:   []string{opencodeRoot, cliRoot},
		Machine: "testmachine",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)

	sourcesByKey := make(map[string]parser.SourceRef, len(discovered))
	for _, src := range discovered {
		sourcesByKey[src.Key] = src
	}
	require.Contains(t, sourcesByKey, sessionPath)
	require.Contains(t, sourcesByKey, cliPath)

	for key, src := range sourcesByKey {
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
			Source: src, Machine: "testmachine",
		})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		parsed := outcome.Results[0].Result.Session
		assert.Equal(t, parser.AgentIcodemate, parsed.Agent)
		switch key {
		case sessionPath:
			assert.Equal(t, "icodemate:ses_vscode", parsed.ID)
			assert.Equal(t, "Hello from vscode", outcome.Results[0].Result.Messages[0].Content)
		case cliPath:
			assert.Equal(t, "icodemate:session-cli", parsed.ID)
			assert.Equal(t, "hello cli", parsed.FirstMessage)
		}
	}
}

// TestIcodemateCLIProviderDiscoversS3Sessions verifies the CLI source set
// scans s3:// projects roots with the icodemate provider segment and agent
// label: discovered sources carry Provider=AgentIcodemate, machine metadata
// derived from the .../<machine>/raw/icodemate layout, and the folded
// tool-result sidecar freshness identity -- never Claude's session or machine
// namespace.
func TestIcodemateCLIProviderDiscoversS3Sessions(t *testing.T) {
	oldList := parser.ListS3Objects
	t.Cleanup(func() { parser.ListS3Objects = oldList })

	root := "s3://bucket/laptop/raw/icodemate"
	sessionURI := root + "/proj/session.jsonl"
	sessionMtime := time.Unix(100, 0)
	sidecarMtime := time.Unix(200, 0)
	parser.ListS3Objects = func(got string) ([]parser.S3Object, error) {
		require.Equal(t, root, got)
		return []parser.S3Object{
			{
				URI:          sessionURI,
				Size:         11,
				LastModified: sessionMtime,
				Fingerprint:  "s3-meta:session",
			},
			{
				URI:          root + "/proj/session/tool-results/out.txt",
				Size:         22,
				LastModified: sidecarMtime,
				Fingerprint:  "s3-meta:sidecar",
			},
		}, nil
	}

	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	src := sources[0]
	assert.Equal(t, parser.AgentIcodemate, src.Provider)
	assert.Equal(t, sessionURI, src.DisplayPath)
	assert.Equal(t, sessionURI, src.FingerprintKey)
	assert.Equal(t, "proj", src.ProjectHint)

	s3, ok := src.Opaque.(parser.S3DiscoveredSource)
	require.True(t, ok, "s3 source carries S3DiscoveredSource opaque")
	assert.Equal(t, sessionURI, s3.URI)
	assert.Equal(t, "laptop", s3.Machine)
	assert.Equal(t, "proj", s3.Project)
	assert.Equal(t, int64(33), s3.Size)
	assert.Equal(t, sidecarMtime.UnixNano(), s3.MtimeNS)
	assert.Equal(t, int64(11), s3.TranscriptSize)
	assert.Equal(t, sessionMtime.UnixNano(), s3.TranscriptMtimeNS)
	assert.Contains(t, s3.Fingerprint, "session")
	assert.Contains(t, s3.Fingerprint, "sidecar")
}

// TestIcodemateCLIProviderParsesMaterializedSource covers the engine's S3
// materialization path: an s3:// session fetched to a local temp file is
// re-parsed through the hybrid provider with a MaterializedFileSource opaque.
// The CLI source set must accept it so a materialized transcript parses onto
// the icodemate agent and fingerprints through the same path.
func TestIcodemateCLIProviderParsesMaterializedSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "my-project")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	path := filepath.Join(projectDir, "session-mat.jsonl")
	testkit.WriteSourceFile(t, path, testkit.ClaudeTranscript("hello materialized"))

	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	materialized := parser.SourceRef{
		Provider:       parser.AgentIcodemate,
		Key:            "s3://bucket/laptop/raw/icodemate/proj/session-mat.jsonl",
		DisplayPath:    "s3://bucket/laptop/raw/icodemate/proj/session-mat.jsonl",
		FingerprintKey: "s3://bucket/laptop/raw/icodemate/proj/session-mat.jsonl",
		ProjectHint:    "my-project",
		Opaque:         sourceset.MaterializedFileSource{Path: path},
	}

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: materialized, Machine: "devbox",
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	sess := outcome.Results[0].Result.Session
	assert.Equal(t, parser.AgentIcodemate, sess.Agent)
	assert.Equal(t, "icodemate:session-mat", sess.ID)
	assert.Equal(t, "hello materialized", sess.FirstMessage)

	fingerprint, err := provider.Fingerprint(t.Context(), materialized)
	require.NoError(t, err)
	// Key is the canonical metadata identity, not the materialized read path.
	assert.Equal(t, materialized.Key, fingerprint.Key)
	assert.Positive(t, fingerprint.Size)
	assert.NotEmpty(t, fingerprint.Hash)
}

// TestIcodemateCLISourceMethods exercises the watch, fingerprint, and
// changed-path surfaces of the terminal CLI projects source set directly.
// A pure-CLI provider (no OpenCode root) must plan a recursive *.jsonl watch
// over the projects root, discover the Claude-format transcript, resolve it
// back through FindSource, fingerprint it, and map a watched path change back
// to exactly the owning source — while ignoring files outside the root.
func TestIcodemateCLISourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := "-Users-dev-code-demo"
	sessionID := "cli-main"
	sourcePath := filepath.Join(root, projectDir, sessionID+".jsonl")
	wrongRoot := t.TempDir()
	outsidePath := filepath.Join(wrongRoot, "other-project", "outside.jsonl")
	testkit.WriteSourceFile(t, sourcePath, testkit.ClaudeTranscript("hello cli source methods"))
	testkit.WriteSourceFile(t, outsidePath, testkit.ClaudeTranscript("outside"))

	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Empty(t, plan.Roots[0].IncludeGlobs,
		"the recursive watcher must admit persisted tool-result sidecars")
	assert.Equal(t, "icodemate:cli-projects:"+root, plan.Roots[0].DebounceKey)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].Key)
	assert.Equal(t, projectDir, discovered[0].ProjectHint)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, sourcePath, fingerprint.Key)
	assert.Positive(t, fingerprint.Size)
	assert.Positive(t, fingerprint.MTimeNS)
	assert.NotEmpty(t, fingerprint.Hash)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)

	require.NoError(t, os.Remove(sourcePath))
	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)

	ignored, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: outsidePath, EventKind: "write", WatchRoot: wrongRoot},
	)
	require.NoError(t, err)
	assert.Empty(t, ignored)
}

func TestIcodemateCLIProviderHonorsContextDuringWork(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "project", "cancel.jsonl")
	testkit.WriteSourceFile(t, path, testkit.ClaudeTranscript("cancel work"))
	testkit.WriteSourceFile(t, filepath.Join(
		root, "project", "cancel", "tool-results", "output.txt",
	), "persisted output\n")

	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "cancel",
	})
	require.NoError(t, err)
	require.True(t, found)

	t.Run("parse", func(t *testing.T) {
		_, err := provider.Parse(
			testkit.NewCancelOnErrCheckContext(t, 2), parser.ParseRequest{Source: source},
		)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("fingerprint", func(t *testing.T) {
		_, err := provider.Fingerprint(testkit.NewCancelOnErrCheckContext(t, 2), source)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("sidecar traversal", func(t *testing.T) {
		_, err := claude.ClaudeLayoutSidecarFiles(
			testkit.NewCancelOnErrCheckContext(t, 2), path,
		)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestIcodemateCLISidecarChangeInvalidatesAndMapsOwningSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	sessionPath := filepath.Join(projectDir, "sidecar-session.jsonl")
	resultPath := filepath.Join(
		projectDir, "sidecar-session", "tool-results", "output.txt",
	)
	testkit.WriteSourceFile(t, resultPath, "first persisted output\n")

	resultPathJSON, err := json.Marshal(resultPath)
	require.NoError(t, err)
	persistedContent, err := json.Marshal(
		"<persisted-output>\nOutput too large. Full output saved to: " +
			resultPath + "\n</persisted-output>",
	)
	require.NoError(t, err)
	testkit.WriteSourceFile(t, sessionPath, strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + string(persistedContent) + `}]},"toolUseResult":{"persistedOutputPath":` + string(resultPathJSON) + `}}`,
	}, "\n")+"\n")

	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "sidecar-session",
	})
	require.NoError(t, err)
	require.True(t, found)
	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	testkit.WriteSourceFile(t, resultPath, "later persisted output\n")
	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, after.Hash,
		"a sidecar-only write must invalidate the owning transcript")

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: resultPath, EventKind: "write", WatchRoot: root,
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sessionPath, changed[0].DisplayPath)

	parsed, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: changed[0], Fingerprint: after,
	})
	require.NoError(t, err)
	require.Len(t, parsed.Results, 1)
	messages := parsed.Results[0].Result.Messages
	require.Len(t, messages, 3)
	require.Len(t, messages[2].ToolResults, 1)
	assert.Equal(t, "later persisted output\n",
		messages[2].ToolResults[0].DecodedContent())
}

func TestIcodemateCLICompositeFingerprintStableAcrossRoots(t *testing.T) {
	t.Parallel()
	transcript := testkit.ClaudeTranscript("same transcript")
	fingerprints := make([]parser.SourceFingerprint, 0, 2)
	for range 2 {
		root := t.TempDir()
		projectDir := filepath.Join(root, "project")
		sessionPath := filepath.Join(projectDir, "session.jsonl")
		resultPath := filepath.Join(
			projectDir, "session", "tool-results", "output.txt",
		)
		testkit.WriteSourceFile(t, sessionPath, transcript)
		testkit.WriteSourceFile(t, resultPath, "same persisted output\n")

		provider, ok := newTestProvider(
			parser.AgentIcodemate, parser.ProviderConfig{Roots: []string{root}},
		)
		require.True(t, ok)
		source, found, err := provider.FindSource(
			t.Context(), parser.FindSourceRequest{RawSessionID: "session"},
		)
		require.NoError(t, err)
		require.True(t, found)
		fingerprint, err := provider.Fingerprint(t.Context(), source)
		require.NoError(t, err)
		fingerprints = append(fingerprints, fingerprint)
	}

	require.Len(t, fingerprints, 2)
	assert.Equal(t, fingerprints[0].Hash, fingerprints[1].Hash,
		"materialization roots must not affect source identity")
}

func TestIcodemateCLIParentToolResultDirectoryChangeMapsSubagentSources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	parentPath := filepath.Join(projectDir, "parent.jsonl")
	childPath := filepath.Join(
		projectDir, "parent", "subagents", "agent-child.jsonl",
	)
	resultPath := filepath.Join(
		projectDir, "parent", "tool-results", "output.txt",
	)
	testkit.WriteSourceFile(t, parentPath, testkit.ClaudeTranscript("parent"))
	testkit.WriteSourceFile(t, childPath, testkit.ClaudeTranscript("child"))
	testkit.WriteSourceFile(t, resultPath, "persisted output\n")

	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: filepath.Dir(resultPath), EventKind: "remove", WatchRoot: root,
	})
	require.NoError(t, err)
	require.Len(t, changed, 2)
	assert.ElementsMatch(t, []string{parentPath, childPath}, []string{
		changed[0].DisplayPath, changed[1].DisplayPath,
	})
}

func TestIcodemateParseSourceSize(t *testing.T) {
	t.Parallel()
	cliRoot := t.TempDir()
	projectDir := filepath.Join(cliRoot, "project")
	sessionPath := filepath.Join(projectDir, "session-cli.jsonl")
	sessionContent := testkit.ClaudeTranscript("cli")
	testkit.WriteSourceFile(t, sessionPath, sessionContent)

	sidecar := filepath.Join(projectDir, "session-cli", "tool-results", "out.txt")
	sidecarPayload := strings.Repeat("a", 4096)
	testkit.WriteSourceFile(t, sidecar, sidecarPayload)

	oversized := filepath.Join(projectDir, "session-cli", "tool-results", "huge.txt")
	testkit.WriteSourceFile(t, oversized, "head")
	require.NoError(t, os.Truncate(oversized, parser.MaxPersistedToolResultSize+4096))

	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{Roots: []string{cliRoot}})
	require.True(t, ok)
	sizer, ok := provider.(parser.ParseSourceSizer)
	require.True(t, ok)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	got, err := sizer.ParseSourceSize(t.Context(), sources[0])
	require.NoError(t, err)
	want := int64(len(sessionContent)) + int64(len(sidecarPayload)) + int64(parser.MaxPersistedToolResultSize)
	assert.Equal(t, want, got)

	_, err = sizer.ParseSourceSize(t.Context(), parser.SourceRef{
		Provider: parser.AgentIcodemate,
		Opaque:   opencode.OpenCodeFormatSource{},
	})
	assert.ErrorIs(t, err, parser.ErrUseDefaultParseSourceSize,
		"OpenCode-layout icodemate sources must defer to default container-aware sizing")
}
