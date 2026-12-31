package sync

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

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
	persistedContentJSON := syncfixture.JSONString(t, persistedContent)
	resultPathJSON := syncfixture.JSONString(t, localResultPath)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":32}}`,
	}, "\n")
	transcriptMtime := time.Date(2026, 6, 24, 12, 16, 0, 0, time.UTC)
	sidecarMtime := transcriptMtime.Add(time.Minute)
	sidecarContent := "full output\n"
	sidecarAvailable := false

	oldFetch := sourcefile.FetchS3Object
	oldStat := sourcefile.StatS3Object
	oldStatClaude := sourcefile.StatClaudeS3Session
	t.Cleanup(func() {
		sourcefile.FetchS3Object = oldFetch
		sourcefile.StatS3Object = oldStat
		sourcefile.StatClaudeS3Session = oldStatClaude
	})
	sourcefile.FetchS3Object = func(got string) (io.ReadCloser, error) {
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
	sourcefile.StatS3Object = func(got string) (parser.S3Object, error) {
		require.Equal(t, path, got)
		return parser.S3Object{
			URI:          path,
			Size:         int64(len(content)),
			LastModified: transcriptMtime,
		}, nil
	}
	sourcefile.StatClaudeS3Session = func(got string) (parser.S3Object, error) {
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

	e := withTestSources(bareEngine(&Engine{
		writer: &sessionwrite.Writer{
			DB:      database,
			Machine: "central",
		},
	}), &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"s3://bucket/laptop/raw/claude"},
		},
	})
	first := e.files.Process(t.Context(), parser.DiscoveredFile{
		Agent:       parser.AgentClaude,
		Path:        path,
		Project:     "test-proj",
		Machine:     "laptop",
		SourceSize:  int64(len(content)),
		SourceMtime: transcriptMtime.UnixNano(),
	})
	require.NoError(t, first.Err)
	written, _, failed, _ := e.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess: first.Results[0].Session,
		Msgs: first.Results[0].Messages,
	}}, sessionwrite.ModeDefault, false)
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
