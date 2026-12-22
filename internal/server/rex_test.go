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
	testRexBin      = "/opt/rex/bin/rex"
	testRexBlockA   = "block:00000000-0000-7000-8000-00000000000a"
	testRexBlockB   = "block:00000000-0000-7000-8000-00000000000b"
	testRexNewBlock = "block:00000000-0000-7000-8000-00000000000c"
	testRexApp      = "client:00000000-0000-7000-8000-0000000000a1"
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
	switch {
	case args[0] == "block" && args[1] == "ls":
		return []byte(strings.Join(f.blocks, "\n") + "\n"), nil
	case args[0] == "block" && args[1] == "call":
		records, ok := f.records[args[3]]
		if !ok {
			return nil, errors.New("block has no method program_resume_records")
		}
		return []byte(records), nil
	case args[0] == "block" && args[1] == "inspect":
		return []byte(`{"session_id":"session:s1","block":{"window_id":"window:of-` +
			args[2] + `"}}`), nil
	case args[0] == "run":
		return []byte(`{"window_id":"window:new","block_ids":["` + testRexNewBlock + `"]}`), nil
	case args[0] == "client":
		return []byte(`{"clients":[
			{"client_id":"client:cli","info":{"kind":"cli"}},
			{"client_id":"` + testRexApp + `","info":{"kind":"app"}}]}`), nil
	default:
		return nil, nil
	}
}

// showTabCalls are the commands that ask the Rex app to show block's tab.
func showTabCalls(block string) []string {
	return []string{
		testRexBin + " block inspect " + block + " --session " + block + " --json",
		testRexBin + " client ls --json",
		testRexBin + " do --client " + testRexApp +
			" session.select session_id=session:s1 window_id=window:of-" + block,
	}
}

func TestResumeInRex(t *testing.T) {
	t.Parallel()
	const (
		listBlocks   = testRexBin + " block ls --all --quiet --short=false"
		recordsA     = testRexBin + " block call --block " + testRexBlockA + " program_resume_records"
		recordsB     = testRexBin + " block call --block " + testRexBlockB + " program_resume_records"
		focusB       = testRexBin + " focus --session " + testRexBlockB + " " + testRexBlockB
		runInFirst   = testRexBin + " run --interactive --json --session " + testRexBlockA
		activate     = "open -a Rex"
		otherSession = `{"records":[{"command":["claude","--resume","other-session"]}]}`
		thisSession  = `{"records":[{"command":["claude","--resume","session-1"]}]}`
	)
	calls := func(parts ...any) []string {
		var all []string
		for _, part := range parts {
			switch v := part.(type) {
			case string:
				all = append(all, v)
			case []string:
				all = append(all, v...)
			}
		}
		return all
	}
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
			cmd: "claude --resume session-1",
			cwd: "/work/app",
			wantCalls: calls(listBlocks, recordsA, recordsB, focusB,
				showTabCalls(testRexBlockB), activate),
		},
		{
			name: "runs the command in the first session when no block runs it",
			rex: fakeRex{
				blocks:  []string{testRexBlockA, testRexBlockB},
				records: map[string]string{testRexBlockA: otherSession, testRexBlockB: `{"records":[]}`},
			},
			cmd: "claude --resume session-1 --model 'model one'",
			cwd: "/work/app",
			wantCalls: calls(listBlocks, recordsA, recordsB,
				runInFirst+" --cwd /work/app -- claude --resume session-1 --model model one",
				showTabCalls(testRexNewBlock), activate),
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
			wantCalls: calls(listBlocks,
				runInFirst+" --cwd /work/app -- claude --resume session-1 --fork-session",
				showTabCalls(testRexNewBlock), activate),
		},
		{
			name: "skips a block that cannot report resume records",
			rex: fakeRex{
				blocks:  []string{testRexBlockA, testRexBlockB},
				records: map[string]string{testRexBlockB: thisSession},
			},
			cmd: "claude --resume session-1",
			wantCalls: calls(listBlocks, recordsA, recordsB, focusB,
				showTabCalls(testRexBlockB), activate),
		},
		{
			name: "leaves the session and directory to Rex when it has none to name",
			rex:  fakeRex{},
			cmd:  "claude --resume session-1",
			wantCalls: calls(listBlocks,
				testRexBin+" run --interactive --json -- claude --resume session-1",
				showTabCalls(testRexNewBlock), activate),
		},
		{
			// The app refuses the request while its Remote Control setting is off.
			name: "succeeds when the app refuses to show the tab",
			rex: fakeRex{
				blocks:  []string{testRexBlockB},
				records: map[string]string{testRexBlockB: thisSession},
				failOn:  "do",
			},
			cmd: "claude --resume session-1",
			wantCalls: calls(listBlocks, recordsB, focusB,
				showTabCalls(testRexBlockB), activate),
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
	t.Parallel()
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
		"run", "--interactive", "--json", "--",
		"cursor", "agent", "--resume", "chat-1", "--workspace", "/work/my app",
	}, runArgs)
}

func TestResumeInRexReportsFailure(t *testing.T) {
	t.Parallel()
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
