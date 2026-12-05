package sessionmaterialize

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"go.kenn.io/agentsview/internal/capture"
	"go.kenn.io/agentsview/internal/shellquote"
	"golang.org/x/text/unicode/norm"
)

var (
	claudeProjectOverride   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	reservedProjectOverride = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)
)

func claudeDestination(cwd, sessionID string) (string, string, string, error) {
	rawHome := os.Getenv("CLAUDE_CONFIG_DIR")
	home := rawHome
	if rawHome != "" && !filepath.IsAbs(rawHome) {
		return "", "", "", errors.New("CLAUDE_CONFIG_DIR must be absolute for materialize; use the absolute path when starting Claude")
	}
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return "", "", "", err
		}
		home = filepath.Join(userHome, ".claude")
	}
	home, err := filepath.Abs(norm.NFC.String(home))
	if err != nil {
		return "", "", "", err
	}
	project := capture.ClaudeProjectDir(cwd)
	var selectedOverride string
	if override := os.Getenv("CLAUDE_CODE_PROJECT_DIR_NAME"); rawHome != "" && claudeProjectOverride.MatchString(override) && !reservedProjectOverride.MatchString(override) {
		project = override
		selectedOverride = override
	}
	return filepath.Join(home, "projects", project, sessionID+".jsonl"), rawHome, selectedOverride, nil
}

// claudeResumeCommand prints the shell line that resumes the session. An
// explicit config dir is repeated with its original spelling so Claude uses
// the same credentials; the project override travels with it.
func claudeResumeCommand(cwd, id, home, project string, windows bool) string {
	if home == "" {
		if windows {
			return "Set-Location -LiteralPath " + shellquote.PowerShell(cwd) + "; if ($?) { claude --resume " + shellquote.PowerShell(id) + " }"
		}
		return "cd " + shellquote.POSIX(cwd) + " && claude --resume " + shellquote.POSIX(id)
	}
	if windows {
		return "Set-Location -LiteralPath " + shellquote.PowerShell(cwd) + "; if ($?) { & { $oldHome = $env:CLAUDE_CONFIG_DIR; $oldProject = $env:CLAUDE_CODE_PROJECT_DIR_NAME; try { $env:CLAUDE_CONFIG_DIR = " + shellquote.PowerShell(home) + "; $env:CLAUDE_CODE_PROJECT_DIR_NAME = " + shellquote.PowerShell(project) + "; claude --resume " + shellquote.PowerShell(id) + " } finally { $env:CLAUDE_CONFIG_DIR = $oldHome; $env:CLAUDE_CODE_PROJECT_DIR_NAME = $oldProject } } }"
	}
	return "cd " + shellquote.POSIX(cwd) + " && CLAUDE_CONFIG_DIR=" + shellquote.POSIX(home) + " CLAUDE_CODE_PROJECT_DIR_NAME=" + shellquote.POSIX(project) + " claude --resume " + shellquote.POSIX(id)
}

// isJSONNull reports whether a present JSON value is the literal null.
func isJSONNull(value jsontext.Value) bool {
	return bytes.Equal(bytes.TrimSpace(value), []byte("null"))
}

// clearClaudeWorktree preserves the transcript while preventing Claude from
// restoring a worktree belonging to the machine that recorded it.
func clearClaudeWorktree(data []byte, sessionID, sourceSessionID string) ([]byte, error) {
	decodeOpts := json.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	var bound bool
	var found bool
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		// Only these fields are read; decoding into a struct skips the rest of
		// each record, such as large tool results, without copying them.
		var entry struct {
			Type            jsontext.Value `json:"type"`
			SessionID       jsontext.Value `json:"sessionId"`
			Message         jsontext.Value `json:"message"`
			WorktreeSession jsontext.Value `json:"worktreeSession"`
		}
		if err := json.Unmarshal(line, &entry, decodeOpts); err != nil {
			return nil, fmt.Errorf("invalid transcript record: %w", err)
		}
		var kind string
		if err := json.Unmarshal(entry.Type, &kind, decodeOpts); err != nil {
			continue
		}
		var id string
		idErr := json.Unmarshal(entry.SessionID, &id, decodeOpts)
		switch kind {
		case "user", "assistant":
			if found || idErr != nil || (id != sessionID && (sourceSessionID == "" || id != sourceSessionID)) {
				continue
			}
			var message map[string]jsontext.Value
			if json.Unmarshal(entry.Message, &message, decodeOpts) != nil {
				continue
			}
			content, ok := message["content"]
			found = ok && !isJSONNull(content)
		case "worktree-state":
			if idErr != nil || !capture.ValidUUID(id) {
				return nil, errors.New("invalid worktree session ID")
			}
			if id == sessionID {
				bound = entry.WorktreeSession != nil && !isJSONNull(entry.WorktreeSession)
			}
		}
	}
	if !found {
		return nil, errors.New("transcript has no messages for this session")
	}
	if !bound {
		return data, nil
	}
	out := data
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	out = fmt.Appendf(out, "{\"type\":\"worktree-state\",\"worktreeSession\":null,\"sessionId\":%q}\n", sessionID)
	return out, nil
}
