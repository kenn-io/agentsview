package rawderive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawsync"
)

func TestSandboxWirePreservesPartialOutcome(t *testing.T) {
	in := ParsedManifest{ReplaceSessionContent: true, Outcome: parser.ParseOutcome{ForceReplace: true, ResultSetComplete: false, ExcludedSessionIDs: []string{"excluded"}, SourceErrors: []parser.SourceError{{SessionID: "failed", SourceKey: "source", Retryable: true, Err: errors.New("private source contents")}}, Results: []parser.ParseResultOutcome{{DataVersion: parser.DataVersionNeedsRetry, RetryReason: "retry", Result: parser.ParseResult{Session: parser.ParsedSession{ID: "good"}}}}}}
	in.Outcome.Results[0].Result.Messages = []parser.ParsedMessage{{ToolCalls: []parser.ParsedToolCall{{ResultEvents: []parser.ParsedToolResultEvent{{RawContentDigest: []byte{1, 2, 3}, Content: "result"}}}}}}
	var encoded bytes.Buffer
	require.NoError(t, encodeParserOutcome(&encoded, in))
	assert.NotContains(t, encoded.String(), "private source contents")
	out, err := decodeParserOutcome(bytes.NewReader(encoded.Bytes()))
	require.NoError(t, err)
	assert.Equal(t, []string{"excluded"}, out.Outcome.ExcludedSessionIDs)
	assert.Equal(t, []byte{1, 2, 3}, out.Outcome.Results[0].Result.Messages[0].ToolCalls[0].ResultEvents[0].RawContentDigest)
	assert.True(t, out.Outcome.ForceReplace)
	assert.True(t, out.ReplaceSessionContent)
	assert.False(t, out.Outcome.ResultSetComplete)
	require.Len(t, out.Outcome.SourceErrors, 1)
	assert.True(t, out.Outcome.SourceErrors[0].Retryable)
	assert.Equal(t, "failed", out.Outcome.SourceErrors[0].SessionID)
	require.Error(t, out.Outcome.SourceErrors[0].Err)
	assert.Equal(t, parser.DataVersionNeedsRetry, out.Outcome.Results[0].DataVersion)
	_, err = decodeParserOutcome(io.MultiReader(bytes.NewReader(encoded.Bytes()), strings.NewReader(" {}")))
	require.Error(t, err)
	_, err = decodeParserOutcome(strings.NewReader(`{"Unexpected":true}`))
	require.ErrorIs(t, err, errParserProtocol)
}

func TestParserProcessHarness(t *testing.T) {
	if os.Getenv("RAW_TEST_CHILD") != "1" {
		return
	}
	switch os.Args[len(os.Args)-1] {
	case "before_ready":
		<-time.After(time.Hour)
	case "blocked":
		os.Stdout.WriteString("READY\n")
		<-time.After(time.Hour)
	case "blocked_stdin":
		os.Stdout.WriteString("READY\n")
		// Report that the parent is writing, then stop reading.
		io.CopyN(os.Stdout, os.Stdin, 1)
		<-time.After(time.Hour)
	case "stdout":
		os.Stdout.WriteString("READY\n")
		for {
			os.Stdout.Write(bytes.Repeat([]byte(" "), 4096))
		}
	case "stderr":
		os.Stdout.WriteString("READY\n")
		for {
			os.Stderr.Write(bytes.Repeat([]byte("x"), 4096))
		}
	case "wrong_ready":
		os.Stdout.WriteString("WRONG\n")
		<-time.After(time.Hour)
	case "malformed":
		os.Stdout.WriteString("READY\n{!")
		<-time.After(time.Hour)
	case "closed_stdout", "nonzero", "success":
		os.Stdout.WriteString("READY\n")
		io.Copy(io.Discard, os.Stdin)
		if err := encodeParserOutcome(os.Stdout, ParsedManifest{Tombstone: true}); err != nil {
			os.Exit(79)
		}
		if os.Args[len(os.Args)-1] == "closed_stdout" {
			os.Stdout.Close()
			<-time.After(time.Hour)
		}
		if os.Args[len(os.Args)-1] == "nonzero" {
			os.Exit(2)
		}
	case "size_exit":
		os.Stdout.WriteString("READY\n")
		io.Copy(io.Discard, os.Stdin)
		os.Exit(parserSizeLimitExitCode)
	case "at_cap", "below_cap", "above_cap":
		os.Stdout.WriteString("READY\n")
		io.Copy(io.Discard, os.Stdin)
		padding := 1022
		if os.Args[len(os.Args)-1] == "below_cap" {
			padding--
		} else if os.Args[len(os.Args)-1] == "above_cap" {
			padding++
		}
		os.Stdout.WriteString("{}" + strings.Repeat(" ", padding))
	}
	os.Exit(0)
}

// manualDeadline is a context whose deadline passes when the test closes
// passed, so that a slow child process cannot miss it.
type manualDeadline struct {
	context.Context

	passed chan struct{}
}

func (c manualDeadline) Done() <-chan struct{} { return c.passed }

func (c manualDeadline) Err() error {
	select {
	case <-c.passed:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestParserProcessKillsAndReaps(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode string
		want error
	}{
		{"before_ready", context.DeadlineExceeded},
		{"blocked", context.DeadlineExceeded},
		{"blocked_stdin", context.DeadlineExceeded},
		{"closed_stdout", context.DeadlineExceeded},
		{"stdout", ErrSizeLimit},
		{"stderr", errParserProtocol},
		{"wrong_ready", errParserProtocol},
		{"malformed", errParserProtocol},
		{"size_exit", ErrSizeLimit},
		{"nonzero", errParserFailed},
		{"success", nil},
		{"below_cap", nil},
		{"at_cap", nil},
		{"above_cap", ErrSizeLimit},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			input := []byte("{}")
			if tc.mode == "blocked_stdin" {
				input = bytes.Repeat([]byte("x"), 1<<20)
			}
			timeout := 10 * time.Second
			if tc.mode == "before_ready" {
				timeout = 2 * time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			deadline := manualDeadline{Context: t.Context(), passed: make(chan struct{})}
			switch tc.mode {
			case "blocked", "blocked_stdin", "closed_stdout":
				ctx = deadline
			}
			childCtx, stopChild := context.WithCancel(ctx)
			defer stopChild()
			cmd := exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestParserProcessHarness$", "--", tc.mode)
			cmd.Env = []string{"RAW_TEST_CHILD=1"}
			var reachErr error
			err := runParserProcess(ctx, stopChild, cmd, input, 1024, 1024, func(src io.Reader) error {
				// The child has printed READY and is still running.
				switch tc.mode {
				case "blocked":
					close(deadline.passed)
				case "blocked_stdin":
					_, reachErr = io.ReadFull(src, make([]byte, 1))
					close(deadline.passed)
				}
				_, err := decodeParserOutcome(src)
				if tc.mode == "closed_stdout" {
					reachErr = err
					close(deadline.passed)
				}
				return err
			})
			require.NoError(t, reachErr, "the child must reach the state under test")
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				assert.NotContains(t, err.Error(), strings.Repeat("x", 16))
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, cmd.ProcessState)
		})
	}
}

func TestSandboxWirePreservesAbsentAndEmptyCollections(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   ParsedManifest
	}{
		{"absent", ParsedManifest{}},
		{"empty_results", ParsedManifest{Outcome: parser.ParseOutcome{Results: []parser.ParseResultOutcome{}, ExcludedSessionIDs: []string{}}}},
		{"absent_messages", ParsedManifest{Outcome: parser.ParseOutcome{Results: []parser.ParseResultOutcome{{}}}}},
		{"empty_messages", ParsedManifest{Outcome: parser.ParseOutcome{Results: []parser.ParseResultOutcome{{Result: parser.ParseResult{Messages: []parser.ParsedMessage{}}}}}}},
		{"empty_calls", ParsedManifest{Outcome: parser.ParseOutcome{Results: []parser.ParseResultOutcome{{Result: parser.ParseResult{Messages: []parser.ParsedMessage{{ToolCalls: []parser.ParsedToolCall{}}}}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			require.NoError(t, encodeParserOutcome(&wire, tc.in))
			out, err := decodeParserOutcome(&wire)
			require.NoError(t, err)
			assert.Equal(t, tc.in, out)
		})
	}
}

func TestParserProcessPreservesCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	childCtx, stopChild := context.WithCancel(ctx)
	defer stopChild()
	cmd := exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestParserProcessHarness$", "--", "blocked")
	cmd.Env = []string{"RAW_TEST_CHILD=1"}
	err := runParserProcess(ctx, stopChild, cmd, []byte("{}"), 1024, 1024, func(src io.Reader) error {
		// The callback starts only after READY; cancellation interrupts a read
		// from an otherwise live child, independently of protocol rejection.
		cancel()
		_, err := io.Copy(io.Discard, src)
		return err
	})
	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, cmd.ProcessState)
}

func TestParserProcessStartFailurePreservesContextError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (context.Context, string)
		want  error
	}{
		{
			name: "deadline_exceeded",
			setup: func(t *testing.T) (context.Context, string) {
				t.Helper()
				ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
				t.Cleanup(cancel)
				return ctx, os.Args[0]
			},
			want: context.DeadlineExceeded,
		},
		{
			name: "canceled",
			setup: func(t *testing.T) (context.Context, string) {
				t.Helper()
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx, os.Args[0]
			},
			want: context.Canceled,
		},
		{
			name: "start_error",
			setup: func(t *testing.T) (context.Context, string) {
				t.Helper()
				return t.Context(), filepath.Join(t.TempDir(), "missing-parser-binary")
			},
			want: ErrSandboxUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, bin := tc.setup(t)
			childCtx, stopChild := context.WithCancel(ctx)
			defer stopChild()
			cmd := exec.CommandContext(childCtx, bin, "-test.run=^TestParserProcessHarness$", "--", "success")
			cmd.Env = []string{"RAW_TEST_CHILD=1"}
			err := runParserProcess(ctx, stopChild, cmd, []byte("{}"), 1024, 1024, func(src io.Reader) error {
				_, err := decodeParserOutcome(src)
				return err
			})
			require.ErrorIs(t, err, tc.want)
			if !errors.Is(tc.want, ErrSandboxUnavailable) {
				require.NotErrorIs(t, err, ErrSandboxUnavailable)
			}
			assert.Nil(t, cmd.Process)
		})
	}
}

func TestSandboxWireRejectsInvalidOutcome(t *testing.T) {
	for _, body := range []string{
		`{"Unexpected":true}`, `{} {}`, `{} garbage`, `{"Outcome":`,
		`{"Outcome":{"SourceErrors":[{}]}}`,
		`{"Outcome":{"Results":[{}]},"Digests":[[]]}`,
	} {
		t.Run(body, func(t *testing.T) {
			out, err := decodeParserOutcome(strings.NewReader(body))
			require.ErrorIs(t, err, errParserProtocol)
			assert.Equal(t, ParsedManifest{}, out)
		})
	}
}

func TestParserOutputWriterEnforcesByteBoundary(t *testing.T) {
	for _, size := range []int{7, 8, 9} {
		t.Run(string(rune('0'+size)), func(t *testing.T) {
			var dst bytes.Buffer
			w := &parserOutputWriter{dst: &dst, remaining: 8}
			n, err := w.Write(bytes.Repeat([]byte("x"), size))
			if size > 8 {
				require.ErrorIs(t, err, ErrSizeLimit)
				assert.Zero(t, n)
				assert.Empty(t, dst.String())
			} else {
				require.NoError(t, err)
				assert.Equal(t, size, n)
				assert.Equal(t, strings.Repeat("x", size), dst.String())
			}
		})
	}
}

func TestSandboxProbeRequiresSourceSentinel(t *testing.T) {
	root := t.TempDir()
	require.Error(t, verifyParserProbe(root))
	require.NoError(t, os.WriteFile(filepath.Join(root, parserProbeFile), []byte("wrong source"), 0o400))
	require.Error(t, verifyParserProbe(root))
	require.NoError(t, os.Remove(filepath.Join(root, parserProbeFile)))
	require.NoError(t, os.WriteFile(filepath.Join(root, parserProbeFile), []byte(parserProbeContent), 0o400))
	require.NoError(t, verifyParserProbe(root))
}

func TestSandboxTombstoneRequiresCanonicalValidation(t *testing.T) {
	p, err := NewSubprocessParser(time.Second)
	require.NoError(t, err)
	_, err = p.Parse(t.Context(), rawsync.CanonicalManifest{Manifest: rawsync.Manifest{Kind: rawsync.ManifestTombstone}}, nil)
	require.ErrorIs(t, err, rawsync.ErrInvalid)
}
