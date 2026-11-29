package sync

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func missingS3ObjectError() error {
	return &types.NoSuchKey{Message: new("not found")}
}

func TestIsMissingS3Object(t *testing.T) {
	for _, tc := range []struct {
		code    string
		status  int
		missing bool
	}{
		{"NoSuchKey", http.StatusNotFound, true},
		{"AccessDenied", http.StatusForbidden, false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, "<Error><Code>"+tc.code+"</Code></Error>")
				}
			}))
			defer server.Close()
			t.Setenv("AWS_S3_ENDPOINT", server.URL)
			t.Setenv("AWS_REGION", "us-east-1")
			t.Setenv("AWS_ACCESS_KEY_ID", "access-key")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-key")

			_, err := parser.StatS3Object("s3://bucket/sidecar.txt")
			require.Error(t, err)
			assert.Equal(t, tc.missing, isMissingS3Object(err), "stat")
			_, err = parser.FetchS3Object("s3://bucket/sidecar.txt")
			require.Error(t, err)
			assert.Equal(t, tc.missing, isMissingS3Object(err), "fetch")
		})
	}
}

func TestRewriteS3ClaudeToolResultLinePreservesUntouchedNumbers(t *testing.T) {
	t.Parallel()

	const (
		sessionURI = "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
		original   = "/home/user-a/.claude/projects/test-proj/parent-session/tool-results/result.txt"
		local      = "/tmp/agentsview-test/result.txt"
	)
	line := `{"future_counter":9007199254740993,"message":{"content":[` +
		`{"type":"tool_result","content":"Full output saved to: ` + original + `"}` +
		`]},"toolUseResult":{"persistedOutputPath":"` + original + `"}}`

	got, changed, sawPersisted, err := rewriteS3ClaudeToolResultLine(
		"/tmp/parent-session.jsonl", sessionURI, line,
		map[string]string{"parent:result.txt": local},
	)

	require.NoError(t, err)
	assert.True(t, changed)
	assert.True(t, sawPersisted)
	assert.Contains(t, got, `"future_counter":9007199254740993`)
	assert.Contains(t, got, local)
}

func TestProcessS3ClaudeFetchesPersistedToolResultSidecar(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/b123.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/tool-results/b123.txt"
	fullOutput := "full output line 1\nfull output line 2\n"
	persistedContentJSON := mustSyncJSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetched := make(map[string]int)
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, missingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 6, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	require.Len(t, res.results[0].Messages, 3)
	require.Len(t, res.results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		parser.DecodeContent(res.results[0].Messages[2].ToolResults[0].ContentRaw),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3IcodemateFetchesPersistedToolResultSidecar(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/icodemate/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/icodemate/test-proj/" +
		"parent-session/tool-results/output.txt"
	localResultPath := "/tmp/icodemate/cli/projects/test-proj/" +
		"parent-session/tool-results/output.txt"
	fullOutput := "full ICodeMate output\n"
	persistedContentJSON := mustSyncJSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview:\npreview only\n</persisted-output>")
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `}}`,
	}, "\n")

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetched := make(map[string]int)
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, missingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentIcodemate,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	assert.Equal(t, parser.AgentIcodemate, res.results[0].Session.Agent)
	assert.Equal(t, "laptop~icodemate:parent-session", res.results[0].Session.ID)
	require.Len(t, res.results[0].Messages, 3)
	require.Len(t, res.results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		parser.DecodeContent(
			res.results[0].Messages[2].ToolResults[0].ContentRaw,
		),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeMissingSidecarKeepsPersistedPreview(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/missing.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/tool-results/missing.txt"
	persistedContent := "<persisted-output>\n" +
		"Output too large. Full output saved to: " + localResultPath +
		"\n\nPreview (first 2KB):\npreview only\n</persisted-output>"
	persistedContentJSON := mustSyncJSONString(t, persistedContent)
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetched := make(map[string]int)
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return nil, missingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 12, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	require.Len(t, res.results[0].Messages, 3)
	require.Len(t, res.results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		persistedContent,
		parser.DecodeContent(res.results[0].Messages[2].ToolResults[0].ContentRaw),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Positive(t, fetched[sidecarPath])
}

func TestProcessS3ClaudeSidecarFetchErrorIsRetryable(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/out.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/tool-results/out.txt"
	persistedContent := "<persisted-output>\n" +
		"Output too large. Full output saved to: " + localResultPath +
		"\n\nPreview (first 2KB):\npreview only\n</persisted-output>"
	persistedContentJSON := mustSyncJSONString(t, persistedContent)
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return nil, errors.New("temporary sidecar failure")
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 12, 30, 0, time.UTC).UnixNano(),
	})

	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "temporary sidecar failure")
	assert.True(t, res.noCacheSkip)
}

func TestProcessS3ClaudeHydratedSidecarReplacesStoredPreview(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/out.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/tool-results/out.txt"
	persistedContent := "<persisted-output>\n" +
		"Output too large. Full output saved to: " + localResultPath +
		"\n\nPreview (first 2KB):\npreview only\n</persisted-output>"
	persistedContentJSON := mustSyncJSONString(t, persistedContent)
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")

	sidecarContent := "full output\n"
	sidecarAvailable := false
	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			if !sidecarAvailable {
				return nil, missingS3ObjectError()
			}
			return io.NopCloser(strings.NewReader(sidecarContent)), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	first := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 14, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, first.err)
	written, _, failed, _ := e.writeBatch([]pendingWrite{{
		sess: first.results[0].Session,
		msgs: first.results[0].Messages,
	}}, syncWriteDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	sidecarAvailable = true
	second := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)) + int64(len(sidecarContent)),
		SourceMtime: time.Date(2026, 6, 24, 12, 15, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, second.err)
	require.True(t, second.forceReplace)
	written, _, failed, _ = e.writeBatch([]pendingWrite{{
		sess:         second.results[0].Session,
		msgs:         second.results[0].Messages,
		forceReplace: second.forceReplace,
	}}, syncWriteDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	msgs, err := database.GetAllMessages(
		t.Context(), "laptop~parent-session",
	)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, sidecarContent, msgs[1].ToolCalls[0].ResultContent)
}

func TestSyncSingleSessionS3ClaudeSidecarOnlyChangeReplacesPreview(
	t *testing.T,
) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/out.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/tool-results/out.txt"
	persistedContent := "<persisted-output>\n" +
		"Output too large. Full output saved to: " + localResultPath +
		"\n\nPreview (first 2KB):\npreview only\n</persisted-output>"
	persistedContentJSON := mustSyncJSONString(t, persistedContent)
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")
	transcriptMtime := time.Date(2026, 6, 24, 12, 16, 0, 0, time.UTC)
	sidecarMtime := transcriptMtime.Add(time.Minute)
	sidecarContent := "full output\n"
	sidecarAvailable := false

	oldFetch := fetchS3Object
	oldStat := statS3Object
	oldStatClaude := statClaudeS3Session
	t.Cleanup(func() {
		fetchS3Object = oldFetch
		statS3Object = oldStat
		statClaudeS3Session = oldStatClaude
	})
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			if !sidecarAvailable {
				return nil, missingS3ObjectError()
			}
			return io.NopCloser(strings.NewReader(sidecarContent)), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}
	statS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         int64(len(content)),
			LastModified: transcriptMtime,
		}, nil
	}
	statClaudeS3Session = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		size := int64(len(content))
		mtime := transcriptMtime
		if sidecarAvailable {
			size += int64(len(sidecarContent))
			mtime = sidecarMtime
		}
		return parser.S3Object{
			URI:          path,
			Size:         size,
			LastModified: mtime,
		}, nil
	}

	e := withTestSources(&Engine{
		db:      database,
		machine: "central",
	}, &engineSources{
		agentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"s3://bucket/laptop/raw/claude"},
		},
	})
	first := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: transcriptMtime.UnixNano(),
	})
	require.NoError(t, first.err)
	written, _, failed, _ := e.writeBatch([]pendingWrite{{
		sess: first.results[0].Session,
		msgs: first.results[0].Messages,
	}}, syncWriteDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	sidecarAvailable = true
	require.NoError(t, e.SyncSingleSession("laptop~parent-session"))

	msgs, err := database.GetAllMessages(
		t.Context(), "laptop~parent-session",
	)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, sidecarContent, msgs[1].ToolCalls[0].ResultContent)
}

// TestProcessS3ClaudeMissingSidecarKeepsStoredHydratedOutput: a sidecar that
// has gone from the bucket leaves only the placeholder in the re-parse, which
// must not replace the hydrated output the archive holds (the Claude-format
// branch of ingest.ReconcileProviderHistory, internal/ingest/history.go).
func TestProcessS3ClaudeMissingSidecarKeepsStoredHydratedOutput(
	t *testing.T,
) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/out.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/tool-results/out.txt"
	persistedContent := "<persisted-output>\n" +
		"Output too large. Full output saved to: " + localResultPath +
		"\n\nPreview (first 2KB):\npreview only\n</persisted-output>"
	persistedContentJSON := mustSyncJSONString(t, persistedContent)
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")
	sidecarContent := "full output\n"
	sidecarAvailable := true
	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			if !sidecarAvailable {
				return nil, missingS3ObjectError()
			}
			return io.NopCloser(strings.NewReader(sidecarContent)), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	first := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)) + int64(len(sidecarContent)),
		SourceMtime: time.Date(2026, 6, 24, 12, 17, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, first.err)
	written, _, failed, _ := e.writeBatch([]pendingWrite{{
		sess:         first.results[0].Session,
		msgs:         first.results[0].Messages,
		forceReplace: first.forceReplace,
	}}, syncWriteDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	sidecarAvailable = false
	second := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 18, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, second.err)
	require.True(t, second.forceReplace)
	written, _, failed, _ = e.writeBatch([]pendingWrite{{
		sess:         second.results[0].Session,
		msgs:         second.results[0].Messages,
		forceReplace: second.forceReplace,
	}}, syncWriteDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	msgs, err := database.GetAllMessages(
		t.Context(), "laptop~parent-session",
	)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, sidecarContent, msgs[1].ToolCalls[0].ResultContent)
}

func TestProcessS3ClaudeFetchesSidecarFromCustomProjectsRoot(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/custom.txt"
	localResultPath := "/mnt/claude-projects/test-proj/" +
		"parent-session/tool-results/custom.txt"
	fullOutput := "custom root output\n"
	persistedContentJSON := mustSyncJSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":19}}`,
	}, "\n")

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetched := make(map[string]int)
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, missingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 11, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	require.Len(t, res.results[0].Messages, 3)
	require.Len(t, res.results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		parser.DecodeContent(res.results[0].Messages[2].ToolResults[0].ContentRaw),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeFetchesCustomRootSidecarWithSubagentsInS3Prefix(
	t *testing.T,
) {
	database := openTestDB(t)
	path := "s3://bucket/archive/subagents/laptop/raw/claude/" +
		"test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/archive/subagents/laptop/raw/claude/" +
		"test-proj/parent-session/tool-results/custom.txt"
	localResultPath := "/mnt/claude-projects/test-proj/" +
		"parent-session/tool-results/custom.txt"
	fullOutput := "custom root output\n"
	persistedContentJSON := mustSyncJSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":19}}`,
	}, "\n")

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetched := make(map[string]int)
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, missingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 13, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	require.Len(t, res.results[0].Messages, 3)
	require.Len(t, res.results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		parser.DecodeContent(res.results[0].Messages[2].ToolResults[0].ContentRaw),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeFetchesSubagentLocalPersistedToolResultSidecar(
	t *testing.T,
) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/agent-sub1.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/agent-sub1/tool-results/sub.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/subagents/agent-sub1/tool-results/sub.txt"
	fullOutput := "subagent output\n"
	persistedContentJSON := mustSyncJSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":16}}`,
	}, "\n")

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetched := make(map[string]int)
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, missingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 7, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	require.Len(t, res.results[0].Messages, 3)
	require.Len(t, res.results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		parser.DecodeContent(res.results[0].Messages[2].ToolResults[0].ContentRaw),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeFetchesParentSidecarWithUnrelatedSubagentsAncestor(
	t *testing.T,
) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/agent-sub1.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/parent.txt"
	localResultPath := "/Users/subagents/.claude/projects/test-proj/" +
		"parent-session/tool-results/parent.txt"
	fullOutput := "parent output\n"
	persistedContentJSON := mustSyncJSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":14}}`,
	}, "\n")

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetched := make(map[string]int)
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, missingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 9, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	require.Len(t, res.results[0].Messages, 3)
	require.Len(t, res.results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		parser.DecodeContent(res.results[0].Messages[2].ToolResults[0].ContentRaw),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeFetchesNestedSubagentLocalPersistedToolResultSidecar(
	t *testing.T,
) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/workflows/wf-123/agent-deep.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/workflows/wf-123/agent-deep/tool-results/out.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/subagents/workflows/wf-123/agent-deep/tool-results/out.txt"
	fullOutput := "nested subagent output\n"
	persistedContentJSON := mustSyncJSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":24}}`,
	}, "\n")

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetched := make(map[string]int)
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, missingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 8, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	require.Len(t, res.results[0].Messages, 3)
	require.Len(t, res.results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		parser.DecodeContent(res.results[0].Messages[2].ToolResults[0].ContentRaw),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeFetchesSidecarWithUnrelatedToolResultsAncestor(
	t *testing.T,
) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/agent-sub1.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/agent-sub1/tool-results/out.txt"
	localResultPath := "/mnt/tool-results/.claude/projects/test-proj/" +
		"parent-session/subagents/agent-sub1/tool-results/out.txt"
	fullOutput := "subagent output\n"
	persistedContentJSON := mustSyncJSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := mustSyncJSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":16}}`,
	}, "\n")

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetched := make(map[string]int)
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, missingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 10, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	require.Len(t, res.results[0].Messages, 3)
	require.Len(t, res.results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		parser.DecodeContent(res.results[0].Messages[2].ToolResults[0].ContentRaw),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestS3ClaudeToolResultRelParsesWindowsPaths(t *testing.T) {
	rel, ok := s3ClaudeToolResultRel(
		`C:\Users\alice\.claude\projects\proj\session\tool-results\win.txt`,
	)

	require.True(t, ok)
	assert.Equal(t, "win.txt", rel)
}

func TestHydrateS3ClaudeSubagentMeta(t *testing.T) {
	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })

	t.Run("downloads sibling meta.json for subagent transcript", func(t *testing.T) {
		dir := t.TempDir()
		sessionPath := filepath.Join(dir, "proj", "parent-1", "subagents", "agent-a1.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
		require.NoError(t, os.WriteFile(sessionPath, []byte("{}\n"), 0o600))
		sessionURI := "s3://bucket/box/raw/claude/proj/parent-1/subagents/agent-a1.jsonl"
		wantMetaURI := "s3://bucket/box/raw/claude/proj/parent-1/subagents/agent-a1.meta.json"
		wantPayload := `{"description":"Audit auth handler: token checks"}`

		var requested []string
		fetchS3Object = func(uri string) (io.ReadCloser, error) {
			requested = append(requested, uri)
			require.Equal(t, wantMetaURI, uri)
			return io.NopCloser(strings.NewReader(wantPayload)), nil
		}

		require.NoError(t, hydrateS3ClaudeSubagentMeta(sessionPath, sessionURI))
		assert.Equal(t, []string{wantMetaURI}, requested)
		got, err := os.ReadFile(strings.TrimSuffix(sessionPath, ".jsonl") + ".meta.json")
		require.NoError(t, err)
		assert.Equal(t, wantPayload, string(got))
	})

	t.Run("ignores missing meta.json", func(t *testing.T) {
		dir := t.TempDir()
		sessionPath := filepath.Join(dir, "proj", "parent-1", "subagents", "agent-a2.jsonl")
		sessionURI := "s3://bucket/box/raw/claude/proj/parent-1/subagents/agent-a2.jsonl"
		fetchS3Object = func(string) (io.ReadCloser, error) {
			return nil, &types.NoSuchKey{}
		}
		require.NoError(t, hydrateS3ClaudeSubagentMeta(sessionPath, sessionURI))
		_, err := os.Stat(strings.TrimSuffix(sessionPath, ".jsonl") + ".meta.json")
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("skips non-subagent transcript without fetching", func(t *testing.T) {
		fetchS3Object = func(uri string) (io.ReadCloser, error) {
			require.FailNowf(t, "unexpected fetch", "uri=%s", uri)
			return nil, nil
		}
		require.NoError(t, hydrateS3ClaudeSubagentMeta(
			filepath.Join(t.TempDir(), "parent-1.jsonl"),
			"s3://bucket/box/raw/claude/proj/parent-1.jsonl",
		))
	})
}

func TestProcessS3ClaudeSubagentReadsMetaTitle(t *testing.T) {
	database := openTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-sess/subagents/agent-sub1.jsonl"
	metaPath := "s3://bucket/laptop/raw/claude/test-proj/parent-sess/subagents/agent-sub1.meta.json"
	content := strings.Join([]string{
		`{"parentUuid":null,"isSidechain":true,"agentId":"sub1","type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","sessionId":"parent-sess","cwd":"/tmp/project","message":{"role":"user","content":"Audit auth handler"}}`,
		`{"parentUuid":"u1","isSidechain":true,"agentId":"sub1","type":"assistant","timestamp":"2024-01-01T00:00:05Z","uuid":"a1","sessionId":"parent-sess","cwd":"/tmp/project","message":{"id":"m1","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"Done."}]}}`,
	}, "\n")
	metaJSON := `{"agentType":"general-purpose","description":"Audit auth handler: token checks","finished":true}`

	oldFetch := fetchS3Object
	t.Cleanup(func() { fetchS3Object = oldFetch })
	fetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case metaPath:
			return io.NopCloser(strings.NewReader(metaJSON)), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Engine{db: database, machine: "central"}
	res := e.processFile(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content) + len(metaJSON)),
		SourceMtime: time.Date(2026, 6, 24, 12, 5, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, res.err)
	require.Len(t, res.results, 1)
	assert.Equal(t, "Audit auth handler: token checks", res.results[0].Session.SessionName)
}

func mustSyncJSONString(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return string(encoded)
}
