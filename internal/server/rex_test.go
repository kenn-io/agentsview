package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testRexBin    = "/opt/rex/bin/rex"
	testRexBlockA = "block:00000000-0000-7000-8000-00000000000a"
	testRexBlockB = "block:00000000-0000-7000-8000-00000000000b"
)

// fakeRex answers rex CLI calls from canned output and records every
// command, so a test can assert the exact commands and their order.
type fakeRex struct {
	blocks  []string
	records map[string]string // block ID -> program_resume_records JSON
	failOn  string            // rex subcommand that fails
	calls   []string
}

func (f *fakeRex) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))
	if name != testRexBin {
		return nil, nil
	}
	if args[0] == f.failOn {
		return nil, errors.New("rex " + args[0] + " failed")
	}
	switch args[0] {
	case "block":
		if args[1] == "ls" {
			return []byte(strings.Join(f.blocks, "\n") + "\n"), nil
		}
		records, ok := f.records[args[3]]
		if !ok {
			return nil, errors.New("block has no method program_resume_records")
		}
		return []byte(records), nil
	default:
		return nil, nil
	}
}

func TestResumeInRex(t *testing.T) {
	const (
		listBlocks   = testRexBin + " block ls --all --quiet --short=false"
		recordsA     = testRexBin + " block call --block " + testRexBlockA + " program_resume_records"
		recordsB     = testRexBin + " block call --block " + testRexBlockB + " program_resume_records"
		focusB       = testRexBin + " focus --session " + testRexBlockB + " " + testRexBlockB
		activate     = "open -a Rex"
		otherSession = `{"records":[{"command":["claude","--resume","other-session"]}]}`
		thisSession  = `{"records":[{"command":["claude","--resume","session-1"]}]}`
	)
	tests := []struct {
		name      string
		rex       fakeRex
		cmd       string
		cwd       string
		fork      bool
		wantCalls []string
	}{
		{
			name: "focuses the block that already runs the session",
			rex: fakeRex{
				blocks:  []string{testRexBlockA, testRexBlockB},
				records: map[string]string{testRexBlockA: otherSession, testRexBlockB: thisSession},
			},
			cmd:       "claude --resume session-1",
			cwd:       "/work/app",
			wantCalls: []string{listBlocks, recordsA, recordsB, focusB, activate},
		},
		{
			name: "runs the command in the first session when no block runs it",
			rex: fakeRex{
				blocks:  []string{testRexBlockA, testRexBlockB},
				records: map[string]string{testRexBlockA: otherSession, testRexBlockB: `{"records":[]}`},
			},
			cmd: "claude --resume session-1 --model 'model one'",
			cwd: "/work/app",
			wantCalls: []string{
				listBlocks, recordsA, recordsB,
				testRexBin + " run --interactive --session " + testRexBlockA +
					" --cwd /work/app -- claude --resume session-1 --model model one",
				activate,
			},
		},
		{
			name: "a fork gets a new window even when its parent is open",
			rex: fakeRex{
				blocks:  []string{testRexBlockA},
				records: map[string]string{testRexBlockA: thisSession},
			},
			cmd:  "claude --resume session-1 --fork-session",
			cwd:  "/work/app",
			fork: true,
			wantCalls: []string{
				listBlocks,
				testRexBin + " run --interactive --session " + testRexBlockA +
					" --cwd /work/app -- claude --resume session-1 --fork-session",
				activate,
			},
		},
		{
			name: "skips a block that cannot report resume records",
			rex: fakeRex{
				blocks:  []string{testRexBlockA, testRexBlockB},
				records: map[string]string{testRexBlockB: thisSession},
			},
			cmd:       "claude --resume session-1",
			wantCalls: []string{listBlocks, recordsA, recordsB, focusB, activate},
		},
		{
			name: "leaves the session and directory to Rex when it has none to name",
			rex:  fakeRex{},
			cmd:  "claude --resume session-1",
			wantCalls: []string{
				listBlocks,
				testRexBin + " run --interactive -- claude --resume session-1",
				activate,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := resumeInRex(t.Context(), tt.rex.run, testRexBin,
				"session-1", tt.cmd, tt.cwd, tt.fork)
			require.NoError(t, err)
			assert.Equal(t, tt.wantCalls, tt.rex.calls)
		})
	}
}

func TestResumeInRexKeepsQuotedArgumentWhole(t *testing.T) {
	var runArgs []string
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "run" {
			runArgs = args
		}
		return nil, nil
	}
	err := resumeInRex(t.Context(), run, testRexBin, "chat-1",
		"cursor agent --resume chat-1 --workspace '/work/my app'", "", false)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"run", "--interactive", "--",
		"cursor", "agent", "--resume", "chat-1", "--workspace", "/work/my app",
	}, runArgs)
}

func TestResumeInRexReportsFailure(t *testing.T) {
	tests := []struct {
		name    string
		rex     fakeRex
		wantErr string
	}{
		{
			name:    "run fails",
			rex:     fakeRex{failOn: "run"},
			wantErr: "running resume command in Rex: rex run failed",
		},
		{
			name: "focus fails",
			rex: fakeRex{
				blocks: []string{testRexBlockA},
				records: map[string]string{
					testRexBlockA: `{"records":[{"command":["claude","--resume","session-1"]}]}`,
				},
				failOn: "focus",
			},
			wantErr: "focusing Rex block: rex focus failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := resumeInRex(t.Context(), tt.rex.run, testRexBin,
				"session-1", "claude --resume session-1", "", false)
			require.EqualError(t, err, tt.wantErr)
			assert.NotContains(t, tt.rex.calls, "open -a Rex",
				"a failed launch must not bring Rex to the front")
		})
	}
}
