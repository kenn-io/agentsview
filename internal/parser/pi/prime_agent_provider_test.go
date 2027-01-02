package pi

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestPrimeAgentProviderParsesFlatSessionAndAttributedUsage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// Prime Agent v0.7.0 can allocate the transcript filename before the
	// session header, so their UUIDs are not guaranteed to match.
	sourcePath := filepath.Join(root, "019c1111-file.jsonl")
	testkit.WriteSourceFile(t, sourcePath, strings.Join([]string{
		`{"type":"session","version":3,"id":"019c1234-session","timestamp":"2026-08-06T12:00:00Z","cwd":"/work/prime-project","parentSession":"/config/.prime/agent/sessions/019c0000-parent.jsonl"}`,
		`{"type":"session_info","id":"info-1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","name":"Investigate scheduler"}`,
		`{"type":"message","id":"user-1","parentId":"info-1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"user","content":"Inspect the scheduler."}}`,
		`{"type":"message","id":"assistant-1","parentId":"user-1","timestamp":"2026-08-06T12:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"I found the issue."}],"provider":"prime-inference","model":"intellect-3","usage":{"input":10,"output":1,"cacheRead":0,"cacheWrite":0}}}`,
		`{"type":"child_usage_attributed","id":"usage-1","parentId":"assistant-1","timestamp":"2026-08-06T12:00:04Z","targetId":"assistant-1","childUsage":{"input":20,"output":6,"cacheRead":5,"cacheWrite":2},"aggregateUsage":{"input":30,"output":7,"cacheRead":5,"cacheWrite":2}}`,
		"",
	}, "\n"))

	provider, ok := newTestProvider(parser.AgentPrimeAgent, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, parser.AgentPrimeAgent, sources[0].Provider)
	assert.Equal(t, sourcePath, sources[0].DisplayPath)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~prime-agent:019c1234-session",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: sources[0],
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.True(t, outcome.ForceReplace)

	result := outcome.Results[0].Result
	assert.Equal(t, "prime-agent:019c1234-session", result.Session.ID)
	assert.Equal(t, parser.AgentPrimeAgent, result.Session.Agent)
	assert.Equal(t, "prime_project", result.Session.Project)
	assert.Equal(t, "devbox", result.Session.Machine)
	assert.Equal(t, "Investigate scheduler", result.Session.SessionName)
	assert.Equal(t, "prime-agent:019c0000-parent", result.Session.ParentSessionID)
	assert.Equal(t, parser.RelFork, result.Session.RelationshipType)
	assert.Equal(t, 37, result.Session.PeakContextTokens)
	assert.Equal(t, 7, result.Session.TotalOutputTokens)

	require.Len(t, result.Messages, 2)
	assert.Equal(t, "Inspect the scheduler.", result.Messages[0].Content)
	assert.Equal(t, "I found the issue.", result.Messages[1].Content)
	assert.Equal(t, "intellect-3", result.Messages[1].Model)
	assert.JSONEq(t, `{
		"input_tokens": 30,
		"output_tokens": 7,
		"cache_read_input_tokens": 5,
		"cache_creation_input_tokens": 2
	}`, string(result.Messages[1].TokenUsage))
}

func TestPrimeAgentParentSessionPathSeparators(t *testing.T) {
	tests := []struct {
		name   string
		header string
	}{
		{
			name:   "POSIX",
			header: `{"type":"session","version":3,"id":"child","timestamp":"2026-08-06T12:00:00Z","cwd":"/work/project","parentSession":"/home/user/.prime/agent/sessions/parent-session.jsonl"}`,
		},
		{
			name:   "Windows",
			header: `{"type":"session","version":3,"id":"child","timestamp":"2026-08-06T12:00:00Z","cwd":"C:\\work\\project","parentSession":"C:\\Users\\user\\.prime\\agent\\sessions\\parent-session.jsonl"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := strings.Join([]string{
				tt.header,
				`{"type":"message","id":"user-1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"hello"}}`,
				"",
			}, "\n")
			session, _ := parsePiLikeTestSession(t, parser.AgentPrimeAgent, content)
			assert.Equal(t, "prime-agent:parent-session", session.ParentSessionID)
		})
	}
}

func TestPrimeAgentAttributedUsageUsesLastKnownTargetAggregate(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"type":"session","version":3,"id":"usage-session","timestamp":"2026-08-06T12:00:00Z","cwd":"/work/project"}`,
		`{"type":"message","id":"user-1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"hello"}}`,
		`{"type":"message","id":"assistant-1","parentId":"user-1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":"hi","model":"gpt-5.4-mini","usage":{"input":10,"output":1}}}`,
		`{"type":"child_usage_attributed","id":"unknown-usage","parentId":"assistant-1","timestamp":"2026-08-06T12:00:03Z","targetId":"missing-assistant","aggregateUsage":{"input":900,"output":90}}`,
		`{"type":"child_usage_attributed","id":"first-usage","parentId":"assistant-1","timestamp":"2026-08-06T12:00:04Z","targetId":"assistant-1","aggregateUsage":{"input":20,"output":3,"cacheRead":4,"cacheWrite":1}}`,
		`{"type":"child_usage_attributed","id":"last-usage","parentId":"first-usage","timestamp":"2026-08-06T12:00:05Z","targetId":"assistant-1","aggregateUsage":{"input":30,"output":7,"cacheRead":5,"cacheWrite":2}}`,
		"",
	}, "\n")

	session, messages := parsePiLikeTestSession(t, parser.AgentPrimeAgent, content)
	require.Len(t, messages, 2)
	assert.Equal(t, 37, messages[1].ContextTokens)
	assert.Equal(t, 7, messages[1].OutputTokens)
	assert.Equal(t, 37, session.PeakContextTokens)
	assert.Equal(t, 7, session.TotalOutputTokens)
}

func TestPrimeAgentFindSourceVerifiesDirectFilenameHeader(t *testing.T) {
	tests := []struct {
		name       string
		directID   string
		fallbackID string
		wantFile   string
	}{
		{
			name:     "matching direct header",
			directID: "target-session",
			wantFile: "target-session.jsonl",
		},
		{
			name:       "mismatched direct header falls back to matching header",
			directID:   "different-session",
			fallbackID: "target-session",
			wantFile:   "actual-transcript.jsonl",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			directPath := filepath.Join(root, "target-session.jsonl")
			testkit.WriteSourceFile(t, directPath,
				`{"type":"session","version":3,"id":"`+tt.directID+`","timestamp":"2026-08-06T12:00:00Z","cwd":"/work/project"}`+"\n")
			if tt.fallbackID != "" {
				testkit.WriteSourceFile(t, filepath.Join(root, "actual-transcript.jsonl"),
					`{"type":"session","version":3,"id":"`+tt.fallbackID+`","timestamp":"2026-08-06T12:00:00Z","cwd":"/work/project"}`+"\n")
			}

			provider, ok := newTestProvider(parser.AgentPrimeAgent, parser.ProviderConfig{
				Roots: []string{root},
			})
			require.True(t, ok)
			found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
				FullSessionID: "prime-agent:target-session",
			})
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, filepath.Join(root, tt.wantFile), found.DisplayPath)
		})
	}
}

func TestPrimeAgentFindSourceRejectsMismatchedStoredHints(t *testing.T) {
	tests := []struct {
		name           string
		useFingerprint bool
	}{
		{name: "stored file path"},
		{name: "fingerprint key", useFingerprint: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			stalePath := filepath.Join(root, "stale-transcript.jsonl")
			matchingPath := filepath.Join(root, "matching-transcript.jsonl")
			testkit.WriteSourceFile(t, stalePath,
				`{"type":"session","version":3,"id":"other-session","timestamp":"2026-08-06T12:00:00Z","cwd":"/work/project"}`+"\n")
			testkit.WriteSourceFile(t, matchingPath,
				`{"type":"session","version":3,"id":"target-session","timestamp":"2026-08-06T12:00:00Z","cwd":"/work/project"}`+"\n")

			provider, ok := newTestProvider(parser.AgentPrimeAgent, parser.ProviderConfig{
				Roots: []string{root},
			})
			require.True(t, ok)
			request := parser.FindSourceRequest{
				FullSessionID: "prime-agent:target-session",
			}
			if tt.useFingerprint {
				request.FingerprintKey = stalePath
			} else {
				request.StoredFilePath = stalePath
			}

			found, ok, err := provider.FindSource(t.Context(), request)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, matchingPath, found.DisplayPath)
		})
	}
}

func TestPrimeAgentParentSessionUsesSiblingHeaderID(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	parentPath := filepath.Join(root, "parent-file-id.jsonl")
	childPath := filepath.Join(root, "child-file-id.jsonl")
	testkit.WriteSourceFile(t, parentPath, strings.Join([]string{
		`{"type":"session","version":3,"id":"parent-header-id","timestamp":"2026-08-06T12:00:00Z","cwd":"/work/project"}`,
		`{"type":"message","id":"parent-user","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"parent"}}`,
		"",
	}, "\n"))
	testkit.WriteSourceFile(t, childPath, strings.Join([]string{
		`{"type":"session","version":3,"id":"child-header-id","timestamp":"2026-08-06T12:01:00Z","cwd":"/work/project","parentSession":"/stale/source/parent-file-id.jsonl"}`,
		`{"type":"message","id":"child-user","parentId":null,"timestamp":"2026-08-06T12:01:01Z","message":{"role":"user","content":"child"}}`,
		"",
	}, "\n"))

	provider, ok := newTestProvider(parser.AgentPrimeAgent, parser.ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)

	var parentID, childParentID string
	for _, source := range sources {
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
			Source: source,
		})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		session := outcome.Results[0].Result.Session
		switch session.ID {
		case "prime-agent:parent-header-id":
			parentID = session.ID
		case "prime-agent:child-header-id":
			childParentID = session.ParentSessionID
		}
	}

	require.NotEmpty(t, parentID)
	assert.Equal(t, parentID, childParentID)
}

func TestPrimeAgentPerChildAttributionPreservesUnattributedSiblings(t *testing.T) {
	t.Parallel()

	t.Run("two children with distinct usage attributed one at a time", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionsDir := filepath.Join(root, "sessions")
		artifactsDir := filepath.Join(root, "session-artifacts")
		parentPath := filepath.Join(sessionsDir, "parent-two.jsonl")
		child1Path := filepath.Join(artifactsDir, "parent-two", "sub-1", "child.jsonl")
		child2Path := filepath.Join(artifactsDir, "parent-two", "sub-2", "child.jsonl")

		parentStage1 := strings.Join([]string{
			`{"type":"session","version":3,"id":"parent-two","timestamp":"2026-08-06T12:00:00Z","cwd":"/work/project"}`,
			`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"delegate"}}`,
			`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`,
			`{"type":"child_usage_attributed","id":"attr-1","parentId":"a1","timestamp":"2026-08-06T12:00:04Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`,
			"",
		}, "\n")
		testkit.WriteSourceFile(t, parentPath, parentStage1)
		testkit.WriteSourceFile(t, child1Path, strings.Join([]string{
			`{"type":"session","version":3,"id":"child-one","timestamp":"2026-08-06T12:00:02Z","cwd":"/work/project"}`,
			`{"type":"message","id":"c1u","parentId":null,"timestamp":"2026-08-06T12:00:02Z","message":{"role":"user","content":"first"}}`,
			`{"type":"message","id":"c1a","parentId":"c1u","timestamp":"2026-08-06T12:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"done 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`,
			"",
		}, "\n"))
		testkit.WriteSourceFile(t, child2Path, strings.Join([]string{
			`{"type":"session","version":3,"id":"child-two","timestamp":"2026-08-06T12:00:05Z","cwd":"/work/project"}`,
			`{"type":"message","id":"c2u","parentId":null,"timestamp":"2026-08-06T12:00:05Z","message":{"role":"user","content":"second"}}`,
			`{"type":"message","id":"c2a","parentId":"c2u","timestamp":"2026-08-06T12:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"interrupted"}],"model":"intellect-3","usage":{"input":40,"output":9}}}`,
			"",
		}, "\n"))

		provider, ok := newTestProvider(parser.AgentPrimeAgent, parser.ProviderConfig{
			Roots: []string{sessionsDir, artifactsDir},
		})
		require.True(t, ok)

		parseOutputs := func() map[string]parser.ParsedSession {
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 3)
			out := make(map[string]parser.ParsedSession, 3)
			for _, src := range sources {
				parsed, err := provider.Parse(t.Context(), parser.ParseRequest{Source: src})
				require.NoError(t, err)
				require.Len(t, parsed.Results, 1)
				s := parsed.Results[0].Result.Session
				out[s.ID] = s
			}
			return out
		}

		// Stage 1: only child-one has reached the parent; child-two keeps its tokens.
		got := parseOutputs()
		assert.Equal(t, 7, got["prime-agent:parent-two"].TotalOutputTokens)
		assert.Equal(t, 0, got["prime-agent:child-one"].TotalOutputTokens)
		assert.Equal(t, "prime-parent-attributed:1:20:6:0:0", got["prime-agent:child-one"].SourceVersion)
		assert.Equal(t, 9, got["prime-agent:child-two"].TotalOutputTokens)
		assert.Empty(t, got["prime-agent:child-two"].SourceVersion)

		// Stage 2: parent records child-two's attribution; both children suppress.
		testkit.WriteSourceFile(t, parentPath, parentStage1+
			`{"type":"child_usage_attributed","id":"attr-2","parentId":"attr-1","timestamp":"2026-08-06T12:00:07Z","targetId":"a1","childUsage":{"input":40,"output":9},"aggregateUsage":{"input":70,"output":16}}`+"\n")
		got = parseOutputs()
		assert.Equal(t, 16, got["prime-agent:parent-two"].TotalOutputTokens)
		assert.Equal(t, 0, got["prime-agent:child-one"].TotalOutputTokens)
		assert.Equal(t, 0, got["prime-agent:child-two"].TotalOutputTokens)
		assert.Equal(t, "prime-parent-attributed:1:40:9:0:0", got["prime-agent:child-two"].SourceVersion)
	})

	t.Run("two children with identical usage only suppress the attributed one", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionsDir := filepath.Join(root, "sessions")
		artifactsDir := filepath.Join(root, "session-artifacts")
		parentPath := filepath.Join(sessionsDir, "parent-same.jsonl")
		child1Path := filepath.Join(artifactsDir, "parent-same", "sub-1", "child.jsonl")
		child2Path := filepath.Join(artifactsDir, "parent-same", "sub-2", "child.jsonl")

		testkit.WriteSourceFile(t, parentPath, strings.Join([]string{
			`{"type":"session","version":3,"id":"parent-same","timestamp":"2026-08-06T12:00:00Z","cwd":"/work/project"}`,
			`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"delegate"}}`,
			`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`,
			`{"type":"child_usage_attributed","id":"attr-1","parentId":"a1","timestamp":"2026-08-06T12:00:04Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`,
			"",
		}, "\n"))
		testkit.WriteSourceFile(t, child1Path, strings.Join([]string{
			`{"type":"session","version":3,"id":"same-1","timestamp":"2026-08-06T12:00:02Z","cwd":"/work/project"}`,
			`{"type":"message","id":"c1u","parentId":null,"timestamp":"2026-08-06T12:00:02Z","message":{"role":"user","content":"first"}}`,
			`{"type":"message","id":"c1a","parentId":"c1u","timestamp":"2026-08-06T12:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"done 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`,
			"",
		}, "\n"))
		testkit.WriteSourceFile(t, child2Path, strings.Join([]string{
			`{"type":"session","version":3,"id":"same-2","timestamp":"2026-08-06T12:00:05Z","cwd":"/work/project"}`,
			`{"type":"message","id":"c2u","parentId":null,"timestamp":"2026-08-06T12:00:05Z","message":{"role":"user","content":"second"}}`,
			`{"type":"message","id":"c2a","parentId":"c2u","timestamp":"2026-08-06T12:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"done 2"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`,
			"",
		}, "\n"))

		provider, ok := newTestProvider(parser.AgentPrimeAgent, parser.ProviderConfig{
			Roots: []string{sessionsDir, artifactsDir},
		})
		require.True(t, ok)

		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 3)

		totals := make(map[string]int, 3)
		for _, src := range sources {
			parsed, err := provider.Parse(t.Context(), parser.ParseRequest{Source: src})
			require.NoError(t, err)
			s := parsed.Results[0].Result.Session
			totals[s.ID] = s.TotalOutputTokens
		}
		assert.Equal(t, 7, totals["prime-agent:parent-same"])
		assert.Equal(t, 0, totals["prime-agent:same-1"])
		assert.Equal(t, 6, totals["prime-agent:same-2"])
	})
}
