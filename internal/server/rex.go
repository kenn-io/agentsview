package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/google/shlex"
	"go.kenn.io/kit/consolewindow"
)

// rexOpenerID identifies Rex, a terminal that is driven through its rex
// CLI. Rex keeps, for each block (a pane), the command its program reported
// for starting it again, so a session that is already open can be found by
// its id and focused instead of being resumed a second time.
const rexOpenerID = "rex"

// commandRunner runs a short-lived command and returns its standard output.
type commandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := consolewindow.CommandContext(ctx, name, args...).Output()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && len(exitErr.Stderr) > 0 {
		return out, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
	}
	return out, err
}

// rexResumeRecords is the result of a Rex terminal block's
// program_resume_records method.
type rexResumeRecords struct {
	Records []struct {
		Command []string `json:"command"`
	} `json:"records"`
}

// resumeInRex shows a session in Rex. When a block already runs the session
// it focuses that block. Otherwise it runs cmd in a new window (a tab) of the
// first session Rex lists. A fork always gets a new window, because the fork
// is a new session even when its parent is open.
func resumeInRex(
	ctx context.Context, run commandRunner, rexBin string,
	sessionID, cmd, cwd string, fork bool,
) error {
	argv, err := shlex.Split(cmd)
	if err != nil {
		return fmt.Errorf("parsing resume command: %w", err)
	}
	// A failed listing is not reported here: the launch below fails for the
	// same reason and returns the error.
	out, _ := run(ctx, rexBin, "block", "ls", "--all", "--quiet", "--short=false")
	blocks := strings.Fields(string(out))

	if !fork {
		if block := rexBlockRunning(ctx, run, rexBin, blocks, sessionID); block != "" {
			// A block ID also names the session that holds the block.
			if _, err := run(ctx, rexBin, "focus", "--session", block, block); err != nil {
				return fmt.Errorf("focusing Rex block: %w", err)
			}
			showRexTab(ctx, run, rexBin, block)
			return activateRex(ctx, run)
		}
	}

	args := []string{"run", "--interactive", "--json"}
	if len(blocks) > 0 {
		// Rex refuses to pick a session when it has more than one.
		args = append(args, "--session", blocks[0])
	}
	if cwd != "" {
		args = append(args, "--cwd", cwd)
	}
	args = append(args, "--")
	args = append(args, argv...)
	out, err = run(ctx, rexBin, args...)
	if err != nil {
		return fmt.Errorf("running resume command in Rex: %w", err)
	}
	var created struct {
		BlockIDs []string `json:"block_ids"`
	}
	if json.Unmarshal(out, &created) == nil && len(created.BlockIDs) > 0 {
		showRexTab(ctx, run, rexBin, created.BlockIDs[0])
	}
	return activateRex(ctx, run)
}

// showRexTab asks each Rex app to show the tab that holds block. The rex
// CLI changes which tab the server calls active, but an app keeps showing
// the tab it was on. An app accepts the request only when its Remote
// Control setting is on, so a refusal is expected and is not an error: the
// session is running either way, and the user selects the tab by hand.
func showRexTab(ctx context.Context, run commandRunner, rexBin, block string) {
	out, err := run(ctx, rexBin, "block", "inspect", block, "--session", block, "--json")
	if err != nil {
		return
	}
	var where struct {
		SessionID string `json:"session_id"`
		Block     struct {
			WindowID string `json:"window_id"`
		} `json:"block"`
	}
	if json.Unmarshal(out, &where) != nil || where.SessionID == "" {
		return
	}
	out, err = run(ctx, rexBin, "client", "ls", "--json")
	if err != nil {
		return
	}
	var connected struct {
		Clients []struct {
			ClientID string `json:"client_id"`
			Info     struct {
				Kind string `json:"kind"`
			} `json:"info"`
		} `json:"clients"`
	}
	if json.Unmarshal(out, &connected) != nil {
		return
	}
	for _, client := range connected.Clients {
		if client.Info.Kind != "app" {
			continue
		}
		_, _ = run(ctx, rexBin, "do", "--client", client.ClientID, "session.select",
			"session_id="+where.SessionID, "window_id="+where.Block.WindowID)
	}
}

// rexBlockRunning returns the first block whose program reported sessionID
// in its resume command, or "" when no block did. A block that cannot answer,
// such as one that is not a terminal, is skipped.
func rexBlockRunning(
	ctx context.Context, run commandRunner, rexBin string,
	blocks []string, sessionID string,
) string {
	for _, block := range blocks {
		out, err := run(ctx, rexBin,
			"block", "call", "--block", block, "program_resume_records")
		if err != nil {
			continue
		}
		var result rexResumeRecords
		if json.Unmarshal(out, &result) != nil {
			continue
		}
		for _, record := range result.Records {
			if slices.Contains(record.Command, sessionID) {
				return block
			}
		}
	}
	return ""
}

// activateRex brings the Rex app to the front. The rex CLI changes focus
// inside Rex but leaves the app behind the browser.
func activateRex(ctx context.Context, run commandRunner) error {
	if _, err := run(ctx, "open", "-a", "Rex"); err != nil {
		return fmt.Errorf("activating Rex: %w", err)
	}
	return nil
}
