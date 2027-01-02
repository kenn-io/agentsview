package sourcefile

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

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
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/b123.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/tool-results/b123.txt"
	fullOutput := "full output line 1\nfull output line 2\n"
	persistedContentJSON := syncfixture.JSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	fetched := make(map[string]int)
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 6, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	require.Len(t, res.Results[0].Messages, 3)
	require.Len(t, res.Results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		res.Results[0].Messages[2].ToolResults[0].DecodedContent(),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3IcodemateFetchesPersistedToolResultSidecar(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/icodemate/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/icodemate/test-proj/" +
		"parent-session/tool-results/output.txt"
	localResultPath := "/tmp/icodemate/cli/projects/test-proj/" +
		"parent-session/tool-results/output.txt"
	fullOutput := "full ICodeMate output\n"
	persistedContentJSON := syncfixture.JSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview:\npreview only\n</persisted-output>")
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	fetched := make(map[string]int)
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentIcodemate,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	assert.Equal(t, parser.AgentIcodemate, res.Results[0].Session.Agent)
	assert.Equal(t, "laptop~icodemate:parent-session", res.Results[0].Session.ID)
	require.Len(t, res.Results[0].Messages, 3)
	require.Len(t, res.Results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		res.Results[0].Messages[2].ToolResults[0].DecodedContent(),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeMissingSidecarKeepsPersistedPreview(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/missing.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/tool-results/missing.txt"
	persistedContent := "<persisted-output>\n" +
		"Output too large. Full output saved to: " + localResultPath +
		"\n\nPreview (first 2KB):\npreview only\n</persisted-output>"
	persistedContentJSON := syncfixture.JSONString(t, persistedContent)
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	fetched := make(map[string]int)
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return nil, syncfixture.MissingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 12, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	require.Len(t, res.Results[0].Messages, 3)
	require.Len(t, res.Results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		persistedContent,
		res.Results[0].Messages[2].ToolResults[0].DecodedContent(),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Positive(t, fetched[sidecarPath])
}

func TestProcessS3ClaudeSidecarFetchErrorIsRetryable(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/out.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/tool-results/out.txt"
	persistedContent := "<persisted-output>\n" +
		"Output too large. Full output saved to: " + localResultPath +
		"\n\nPreview (first 2KB):\npreview only\n</persisted-output>"
	persistedContentJSON := syncfixture.JSONString(t, persistedContent)
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return nil, errors.New("temporary sidecar failure")
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 12, 30, 0, time.UTC).UnixNano(),
	})

	require.Error(t, res.Err)
	assert.Contains(t, res.Err.Error(), "temporary sidecar failure")
	assert.True(t, res.NoCacheSkip)
}

func TestProcessS3ClaudeHydratedSidecarReplacesStoredPreview(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/out.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/tool-results/out.txt"
	persistedContent := "<persisted-output>\n" +
		"Output too large. Full output saved to: " + localResultPath +
		"\n\nPreview (first 2KB):\npreview only\n</persisted-output>"
	persistedContentJSON := syncfixture.JSONString(t, persistedContent)
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")

	sidecarContent := "full output\n"
	sidecarAvailable := false
	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			if !sidecarAvailable {
				return nil, syncfixture.MissingS3ObjectError()
			}
			return io.NopCloser(strings.NewReader(sidecarContent)), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	first := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 14, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, first.Err)
	written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: first.Results[0].Session,
		Msgs: first.Results[0].Messages,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	sidecarAvailable = true
	second := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)) + int64(len(sidecarContent)),
		SourceMtime: time.Date(2026, 6, 24, 12, 15, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, second.Err)
	require.True(t, second.ForceReplace)
	written, _, failed, _ = e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         second.Results[0].Session,
		Msgs:         second.Results[0].Messages,
		ForceReplace: second.ForceReplace,
	}}, sessionwrite.ModeDefault, false)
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

// TestProcessS3ClaudeMissingSidecarKeepsStoredHydratedOutput: a sidecar that
// has gone from the bucket leaves only the placeholder in the re-parse, which
// must not replace the hydrated output the archive holds (the Claude-format
// branch of ingest.ReconcileProviderHistory, internal/ingest/history.go).
func TestProcessS3ClaudeMissingSidecarKeepsStoredHydratedOutput(
	t *testing.T,
) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/out.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/tool-results/out.txt"
	persistedContent := "<persisted-output>\n" +
		"Output too large. Full output saved to: " + localResultPath +
		"\n\nPreview (first 2KB):\npreview only\n</persisted-output>"
	persistedContentJSON := syncfixture.JSONString(t, persistedContent)
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")
	sidecarContent := "full output\n"
	sidecarAvailable := true
	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			if !sidecarAvailable {
				return nil, syncfixture.MissingS3ObjectError()
			}
			return io.NopCloser(strings.NewReader(sidecarContent)), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	first := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)) + int64(len(sidecarContent)),
		SourceMtime: time.Date(2026, 6, 24, 12, 17, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, first.Err)
	written, _, failed, _ := e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         first.Results[0].Session,
		Msgs:         first.Results[0].Messages,
		ForceReplace: first.ForceReplace,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	sidecarAvailable = false
	second := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 18, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, second.Err)
	require.True(t, second.ForceReplace)
	written, _, failed, _ = e.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         second.Results[0].Session,
		Msgs:         second.Results[0].Messages,
		ForceReplace: second.ForceReplace,
	}}, sessionwrite.ModeDefault, false)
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
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/custom.txt"
	localResultPath := "/mnt/claude-projects/test-proj/" +
		"parent-session/tool-results/custom.txt"
	fullOutput := "custom root output\n"
	persistedContentJSON := syncfixture.JSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":19}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	fetched := make(map[string]int)
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 11, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	require.Len(t, res.Results[0].Messages, 3)
	require.Len(t, res.Results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		res.Results[0].Messages[2].ToolResults[0].DecodedContent(),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeFetchesCustomRootSidecarWithSubagentsInS3Prefix(
	t *testing.T,
) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/archive/subagents/laptop/raw/claude/" +
		"test-proj/parent-session.jsonl"
	sidecarPath := "s3://bucket/archive/subagents/laptop/raw/claude/" +
		"test-proj/parent-session/tool-results/custom.txt"
	localResultPath := "/mnt/claude-projects/test-proj/" +
		"parent-session/tool-results/custom.txt"
	fullOutput := "custom root output\n"
	persistedContentJSON := syncfixture.JSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":19}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	fetched := make(map[string]int)
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 13, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	require.Len(t, res.Results[0].Messages, 3)
	require.Len(t, res.Results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		res.Results[0].Messages[2].ToolResults[0].DecodedContent(),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeFetchesSubagentLocalPersistedToolResultSidecar(
	t *testing.T,
) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/agent-sub1.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/agent-sub1/tool-results/sub.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/subagents/agent-sub1/tool-results/sub.txt"
	fullOutput := "subagent output\n"
	persistedContentJSON := syncfixture.JSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":16}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	fetched := make(map[string]int)
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, syncfixture.MissingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 7, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	require.Len(t, res.Results[0].Messages, 3)
	require.Len(t, res.Results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		res.Results[0].Messages[2].ToolResults[0].DecodedContent(),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeFetchesParentSidecarWithUnrelatedSubagentsAncestor(
	t *testing.T,
) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/agent-sub1.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/tool-results/parent.txt"
	localResultPath := "/Users/subagents/.claude/projects/test-proj/" +
		"parent-session/tool-results/parent.txt"
	fullOutput := "parent output\n"
	persistedContentJSON := syncfixture.JSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":14}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	fetched := make(map[string]int)
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, syncfixture.MissingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 9, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	require.Len(t, res.Results[0].Messages, 3)
	require.Len(t, res.Results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		res.Results[0].Messages[2].ToolResults[0].DecodedContent(),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeFetchesNestedSubagentLocalPersistedToolResultSidecar(
	t *testing.T,
) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/workflows/wf-123/agent-deep.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/workflows/wf-123/agent-deep/tool-results/out.txt"
	localResultPath := "/Users/alice/.claude/projects/test-proj/" +
		"parent-session/subagents/workflows/wf-123/agent-deep/tool-results/out.txt"
	fullOutput := "nested subagent output\n"
	persistedContentJSON := syncfixture.JSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":24}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	fetched := make(map[string]int)
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, syncfixture.MissingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 8, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	require.Len(t, res.Results[0].Messages, 3)
	require.Len(t, res.Results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		res.Results[0].Messages[2].ToolResults[0].DecodedContent(),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestProcessS3ClaudeFetchesSidecarWithUnrelatedToolResultsAncestor(
	t *testing.T,
) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/agent-sub1.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/" +
		"parent-session/subagents/agent-sub1/tool-results/out.txt"
	localResultPath := "/mnt/tool-results/.claude/projects/test-proj/" +
		"parent-session/subagents/agent-sub1/tool-results/out.txt"
	fullOutput := "subagent output\n"
	persistedContentJSON := syncfixture.JSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+localResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":16}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	fetched := make(map[string]int)
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		fetched[got]++
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader(fullOutput)), nil
		case strings.TrimSuffix(path, ".jsonl") + ".meta.json":
			return nil, syncfixture.MissingS3ObjectError()
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 10, 0, 0, time.UTC).UnixNano(),
	})

	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	require.Len(t, res.Results[0].Messages, 3)
	require.Len(t, res.Results[0].Messages[2].ToolResults, 1)
	assert.Equal(t,
		fullOutput,
		res.Results[0].Messages[2].ToolResults[0].DecodedContent(),
	)
	assert.Equal(t, 1, fetched[path])
	assert.Equal(t, 1, fetched[sidecarPath])
}

func TestS3ClaudeToolResultRelParsesWindowsPaths(t *testing.T) {
	t.Parallel()
	rel, ok := s3ClaudeToolResultRel(
		`C:\Users\alice\.claude\projects\proj\session\tool-results\win.txt`,
	)

	require.True(t, ok)
	assert.Equal(t, "win.txt", rel)
}

func TestHydrateS3ClaudeSubagentMeta(t *testing.T) {
	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })

	t.Run("skips non-subagent transcript without fetching", func(t *testing.T) {
		FetchS3Object = func(uri string) (io.ReadCloser, error) {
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
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-sess/subagents/agent-sub1.jsonl"
	metaPath := "s3://bucket/laptop/raw/claude/test-proj/parent-sess/subagents/agent-sub1.meta.json"
	content := strings.Join([]string{
		`{"parentUuid":null,"isSidechain":true,"agentId":"sub1","type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","sessionId":"parent-sess","cwd":"/tmp/project","message":{"role":"user","content":"Audit auth handler"}}`,
		`{"parentUuid":"u1","isSidechain":true,"agentId":"sub1","type":"assistant","timestamp":"2024-01-01T00:00:05Z","uuid":"a1","sessionId":"parent-sess","cwd":"/tmp/project","message":{"id":"m1","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"Done."}]}}`,
	}, "\n")
	metaJSON := `{"agentType":"general-purpose","description":"Audit auth handler: token checks","finished":true}`

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case metaPath:
			return io.NopCloser(strings.NewReader(metaJSON)), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content) + len(metaJSON)),
		SourceMtime: time.Date(2026, 6, 24, 12, 5, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	assert.Equal(t, "Audit auth handler: token checks", res.Results[0].Session.SessionName)
}

func TestProcessS3ClaudeDamagedToolUseIDDoesNotAttachSidecarToWrongCall(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-damaged.jsonl"
	sidecarPath := "s3://bucket/laptop/raw/claude/test-proj/parent-damaged/tool-results/out.txt"
	localResultPath := "/tmp/projects/test-proj/parent-damaged/tool-results/out.txt"
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","sessionId":"parent-damaged","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","sessionId":"parent-damaged","message":{"content":[{"type":"tool_use","id":"c-\ud83d","name":"Bash","input":{"command":"ls"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","sessionId":"parent-damaged","message":{"content":[{"type":"tool_result","tool_use_id":"c-` + "\xff" + `","content":"<persisted-output>Output too large. Full output saved to: ` + localResultPath + `</persisted-output>","is_error":false}]},"toolUseResult":{"persistedOutputPath":"` + localResultPath + `","persistedOutputSize":12}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case sidecarPath:
			return io.NopCloser(strings.NewReader("secret-bytes")), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 15, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	for _, msg := range res.Results[0].Messages {
		for _, tr := range msg.ToolResults {
			assert.NotEqual(t, "c-\ufffd", tr.ToolUseID)
			assert.NotContains(t, tr.DecodedContent(), "secret-bytes")
		}
	}
}

func TestProcessS3ClaudeDamagedSecondBlockKeepsFirstSidecarWithoutMisattribution(t *testing.T) {
	for _, tc := range []struct {
		name      string
		secondRaw string
	}{
		{
			name:      "damaged_second_filename",
			secondRaw: `<persisted-output>\nOutput too large. Full output saved to: /tmp/projects/test-proj/parent-multi/tool-results/second-\ud83d.txt\n</persisted-output>`,
		},
		{
			name:      "damaged_second_label_surrogate",
			secondRaw: `<persisted-output>\nOutput too large. Full output saved to\ud83d: /tmp/projects/test-proj/parent-multi/tool-results/second.txt\n</persisted-output>`,
		},
		{
			name:      "damaged_second_label_raw_utf8",
			secondRaw: "<persisted-output>\\nOutput too large. Full output saved t\xff: /tmp/projects/test-proj/parent-multi/tool-results/second.txt\\n</persisted-output>",
		},
		{
			name:      "damaged_second_label_raw_utf8_with_quoted_first_preview",
			secondRaw: "<persisted-output>\\nOutput too large. Full output saved t\xff: /tmp/projects/test-proj/parent-multi/tool-results/second.txt\\n\\nPreview:\\nFull output saved to: /tmp/projects/test-proj/parent-multi/tool-results/first.txt\\n</persisted-output>",
		},
		{
			name:      "damaged_second_label_surrogate_with_quoted_first_preview",
			secondRaw: `<persisted-output>\nOutput too large. Full output saved to\ud83d: /tmp/projects/test-proj/parent-multi/tool-results/second.txt\n\nPreview:\nFull output saved to: /tmp/projects/test-proj/parent-multi/tool-results/first.txt\n</persisted-output>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			path := "s3://bucket/laptop/raw/claude/test-proj/parent-multi.jsonl"
			firstSidecarURI := "s3://bucket/laptop/raw/claude/test-proj/parent-multi/tool-results/first.txt"
			firstLocalPath := "/tmp/projects/test-proj/parent-multi/tool-results/first.txt"
			content := strings.Join([]string{
				`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","sessionId":"parent-multi","message":{"content":"run both"},"cwd":"/tmp/project"}`,
				`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","sessionId":"parent-multi","message":{"content":[{"type":"tool_use","id":"call-1","name":"Bash","input":{"command":"one"}},{"type":"tool_use","id":"call-2","name":"Bash","input":{"command":"two"}}]}}`,
				`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","sessionId":"parent-multi","extra":{"\ud83d":1,"\ud83e":2},"toolUseResult":{"persistedOutputPath":"` + firstLocalPath + `"},"message":{"content":[{"type":"tool_result","tool_use_id":"call-1","content":"<persisted-output>\nOutput too large. Full output saved to: ` + firstLocalPath + `\n</persisted-output>","is_error":false},{"type":"tool_result","tool_use_id":"call-2","content":"` + tc.secondRaw + `","is_error":false}]}}`,
			}, "\n")

			oldFetch := FetchS3Object
			t.Cleanup(func() { FetchS3Object = oldFetch })
			FetchS3Object = func(got string) (io.ReadCloser, error) {
				switch got {
				case path:
					return io.NopCloser(strings.NewReader(content)), nil
				case firstSidecarURI:
					return io.NopCloser(strings.NewReader("first-s3-payload")), nil
				default:
					return nil, errors.New("unexpected s3 fetch: " + got)
				}
			}

			e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
			res := e.Process(t.Context(), parser.DiscoveredFile{
				Agent:       parser.AgentClaude,
				Path:        path,
				Project:     "test-proj",
				Machine:     "laptop",
				SourceSize:  int64(len(content)),
				SourceMtime: time.Date(2026, 6, 24, 12, 16, 0, 0, time.UTC).UnixNano(),
			})
			require.NoError(t, res.Err)
			require.Len(t, res.Results, 1)

			byID := map[string]string{}
			for _, msg := range res.Results[0].Messages {
				for _, tr := range msg.ToolResults {
					byID[tr.ToolUseID] = tr.DecodedContent()
				}
			}
			assert.Contains(t, byID["call-1"], "first-s3-payload", "first valid sidecar must stay resolved")
			assert.NotContains(t, byID["call-2"], "first-s3-payload", "damaged second block must not receive first sidecar payload")
		})
	}
}

func TestProcessS3ClaudeRejectsDuplicateToolUseID(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	path := "s3://bucket/laptop/raw/claude/test-proj/parent-dup.jsonl"
	firstSidecarURI := "s3://bucket/laptop/raw/claude/test-proj/parent-dup/tool-results/first.txt"
	secondSidecarURI := "s3://bucket/laptop/raw/claude/test-proj/parent-dup/tool-results/second.txt"
	firstLocalPath := "/tmp/projects/test-proj/parent-dup/tool-results/first.txt"
	secondLocalPath := "/tmp/projects/test-proj/parent-dup/tool-results/second.txt"
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","sessionId":"parent-dup","message":{"content":"run both"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","sessionId":"parent-dup","message":{"content":[{"type":"tool_use","id":"call-1","name":"Bash","input":{"command":"one"}},{"type":"tool_use","id":"call-2","name":"Bash","input":{"command":"two"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","sessionId":"parent-dup","message":{"content":[{"type":"tool_result","tool_use_id":"call-1","tool_use_id":"call-2","content":"<persisted-output>\nOutput too large. Full output saved to: ` + firstLocalPath + `\n</persisted-output>","is_error":false},{"type":"tool_result","tool_use_id":"call-2","content":"<persisted-output>\nOutput too large. Full output saved to: ` + secondLocalPath + `\n</persisted-output>","is_error":false}]}}`,
	}, "\n")

	oldFetch := FetchS3Object
	t.Cleanup(func() { FetchS3Object = oldFetch })
	FetchS3Object = func(got string) (io.ReadCloser, error) {
		switch got {
		case path:
			return io.NopCloser(strings.NewReader(content)), nil
		case firstSidecarURI:
			return io.NopCloser(strings.NewReader("first-s3-payload")), nil
		case secondSidecarURI:
			return io.NopCloser(strings.NewReader("second-s3-payload")), nil
		default:
			return nil, errors.New("unexpected s3 fetch: " + got)
		}
	}

	e := &Processor{Writer: &sessionwrite.Writer{DB: database, Machine: "central"}}
	res := e.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: time.Date(2026, 6, 24, 12, 16, 0, 0, time.UTC).UnixNano(),
	})
	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)

	for _, msg := range res.Results[0].Messages {
		for _, tr := range msg.ToolResults {
			assert.NotContains(t, tr.DecodedContent(), "first-s3-payload")
			assert.NotContains(t, tr.DecodedContent(), "second-s3-payload")
		}
	}
}
