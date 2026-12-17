package parser

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Delta persists every agent conversation in one replicated CRDT database per
// account (<data dir>/user_<id>/data.sqlite). That database is a versioned node
// store, not a row-per-conversation schema AgentsView can query, so this
// provider reads conversations through the `delta` CLI's JSON transcript
// contract instead of decoding the store directly. Only conversation content
// is read: thread membership, lineage, message text, tool calls, and per-item
// model attribution.

const (
	// deltaIDPrefix namespaces Delta session IDs. Raw IDs are the opaque Delta
	// thread IDs, which the CLI accepts as selectors.
	deltaIDPrefix = "delta:"

	// deltaStoreDBName is the replicated conversation database inside each
	// per-account Delta data directory.
	deltaStoreDBName = "data.sqlite"

	// deltaCurrentUserFile names the active account's data directory relative
	// to a Delta root.
	deltaCurrentUserFile = "current-user"

	// deltaCLIEnvOverride points this provider at an alternate `delta`
	// executable for tests and for installations outside PATH.
	deltaCLIEnvOverride = "AGENTSVIEW_DELTA_CLI"

	// deltaCLIMaxOutputBytes bounds one CLI response so a single oversized
	// transcript cannot exhaust daemon memory.
	deltaCLIMaxOutputBytes = 128 << 20

	// deltaWatchMaxLineBytes bounds one JSONL item; tool results are embedded in
	// a single line.
	deltaWatchMaxLineBytes = 16 << 20

	// deltaCLIWaitDelay bounds how long a finished or killed CLI process may keep
	// its output pipes open through a surviving grandchild.
	deltaCLIWaitDelay = 2 * time.Second
)

// deltaCLIRequestTimeout bounds one metadata or transcript request. Some
// persisted threads hang in the CLI (a thread whose content was never
// materialized locally), so every call carries its own deadline: the store
// fan-out records a per-session source error for a timed-out thread, while the
// daemon's reconcile pass treats the failed source as a failed pass and retries
// it later. Variables so tests can exercise the timeout without waiting.
var (
	deltaCLIRequestTimeout = 10 * time.Second
	deltaCLIWatchTimeout   = 90 * time.Second
)

// errDeltaCLITimeout reports a request that exceeded its own deadline, so
// callers can distinguish a hung thread from a cancelled sync pass.
var errDeltaCLITimeout = errors.New("delta CLI request timed out")

// deltaDataDir returns the Delta data directory that owns a conversation
// store. Stores always live at <data dir>/<account>/data.sqlite.
func deltaDataDir(storePath string) string {
	return filepath.Dir(filepath.Dir(storePath))
}

// deltaCLIPath resolves the executable used to read Delta threads.
func deltaCLIPath() string {
	if path := strings.TrimSpace(os.Getenv(deltaCLIEnvOverride)); path != "" {
		return path
	}
	return "delta"
}

// deltaCLIEnv returns the child environment for the Delta CLI. It drops
// DELTA_CURRENT_THREAD_ID, which would otherwise make Delta refuse transcript
// inspection of the thread that launched AgentsView.
func deltaCLIEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if name == "DELTA_CURRENT_THREAD_ID" {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// deltaCappedBuffer collects command output up to a fixed limit and fails the
// write that would exceed it instead of growing without bound.
type deltaCappedBuffer struct {
	limit int
	buf   []byte
}

func (b *deltaCappedBuffer) Write(p []byte) (int, error) {
	if len(b.buf)+len(p) > b.limit {
		return 0, fmt.Errorf("delta CLI output exceeded %d bytes", b.limit)
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *deltaCappedBuffer) Bytes() []byte { return b.buf }

// runDeltaCLI runs one Delta CLI command against the Delta data directory that
// owns the store this provider keyed on, and returns its stdout. Passing the
// data directory is what keeps the CLI's answer and the provider's virtual
// paths tied to the same account store when more than one root is configured.
// Delta reports errors on stderr as plain text with a non-zero exit code.
func runDeltaCLI(
	ctx context.Context, timeout time.Duration, dataDir string, args ...string,
) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := args
	if dataDir != "" {
		fullArgs = append([]string{"--database-dir", dataDir}, args...)
	}
	cmd := exec.CommandContext(runCtx, deltaCLIPath(), fullArgs...)
	cmd.Env = deltaCLIEnv()
	stdout := &deltaCappedBuffer{limit: deltaCLIMaxOutputBytes}
	stderr := &deltaCappedBuffer{limit: 64 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = deltaCLIWaitDelay
	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("%w: delta %s", errDeltaCLITimeout, strings.Join(args, " "))
	}
	if message := strings.TrimSpace(string(stderr.Bytes())); message != "" {
		return nil, fmt.Errorf("delta %s: %w: %s", args[0], err, message)
	}
	return nil, fmt.Errorf("delta %s: %w", args[0], err)
}

// deltaThreadMeta is one row of `delta thread list --json`.
type deltaThreadMeta struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Archived       bool   `json:"archived"`
	Status         string `json:"status"`
	CreatedAtUTC   string `json:"created_at_utc"`
	Index          int    `json:"index"`
	GeneratedTitle string `json:"generated_title"`
	Summary        string `json:"summary"`
	Current        bool   `json:"current"`
}

// deltaTreeRow is one child row of `delta thread tree --json`. Delta lists only
// descendants; the tree's root is named by RootID/RootName.
type deltaTreeRow struct {
	ID           string `json:"id"`
	ParentID     string `json:"parent_id"`
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	Archived     bool   `json:"archived"`
	AgentSpawned bool   `json:"agent_spawned"`
	Current      bool   `json:"current"`
}

type deltaTreePage struct {
	RootID     string         `json:"root_id"`
	RootName   string         `json:"root_name"`
	Threads    []deltaTreeRow `json:"threads"`
	NextCursor *int           `json:"next_cursor"`
}

// deltaThreadTranscript is the conversation projection of one thread: message
// boundaries with timestamps, roles, and transcript offsets, which is all this
// provider needs for a freshness stamp.
type deltaThreadTranscript struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Messages []deltaFullMsg `json:"messages"`
}

// deltaFullMsg is one message boundary. StartByte and EndByte are offsets into
// the rendered transcript, so they advance while a message is still streaming.
type deltaFullMsg struct {
	Number       int    `json:"number"`
	Role         string `json:"role"`
	CreatedAtUTC string `json:"created_at_utc"`
	StartByte    int64  `json:"start_byte"`
	EndByte      int64  `json:"end_byte"`
}

// deltaSearchHit is one row of `delta thread search --local --json`; the
// repositories list is the thread's project attribution.
type deltaSearchHit struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Repositories []string `json:"repositories"`
}

type deltaSearchResponse struct {
	Hits []deltaSearchHit `json:"hits"`
}

// deltaWatchEntry is one line of the `delta thread watch` JSONL stream. Frames
// carry a type and no item; transcript records carry an item.
type deltaWatchEntry struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id"`
	Item     *deltaWatchItem `json:"item"`
}

// deltaWatchItem is one persisted transcript record. CreatedAt is epoch
// milliseconds; every item of one assistant turn shares the turn's timestamp.
type deltaWatchItem struct {
	ID        string           `json:"id"`
	Kind      string           `json:"kind"`
	TurnID    string           `json:"turn_id"`
	Author    deltaWatchAuthor `json:"author"`
	CreatedAt int64            `json:"created_at"`
	Content   jsontext.Value   `json:"content"`
}

type deltaWatchAuthor struct {
	Name string `json:"name"`
}

type deltaWatchText struct {
	Text string `json:"text"`
}

type deltaWatchAgentMessage struct {
	Sender string `json:"sender"`
	Text   string `json:"text"`
}

type deltaWatchToolCall struct {
	ToolCallID string                   `json:"toolCallId"`
	Name       string                   `json:"name"`
	Title      string                   `json:"title"`
	Kind       string                   `json:"kind"`
	Status     string                   `json:"status"`
	RawInput   jsontext.Value           `json:"rawInput"`
	RawOutput  jsontext.Value           `json:"rawOutput"`
	Content    []deltaWatchToolContent  `json:"content"`
	Locations  []deltaWatchToolLocation `json:"locations"`
}

type deltaWatchToolContent struct {
	Type    string              `json:"type"`
	Content deltaWatchToolInner `json:"content"`
}

type deltaWatchToolInner struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type deltaWatchToolLocation struct {
	Path string `json:"path"`
}

// deltaListThreads returns every persisted thread in the data directory.
func deltaListThreads(ctx context.Context, dataDir string) ([]deltaThreadMeta, error) {
	out, err := runDeltaCLI(ctx, deltaCLIRequestTimeout, dataDir, "thread", "list", "--json")
	if err != nil {
		return nil, err
	}
	var threads []deltaThreadMeta
	if err := json.Unmarshal(out, &threads); err != nil {
		return nil, fmt.Errorf("decoding delta thread list: %w", err)
	}
	return threads, nil
}

// deltaSearchRepositories maps each local thread ID to its first repository
// name. It is best-effort: a store with no indexed metadata still parses, it
// just has no project attribution.
func deltaSearchRepositories(ctx context.Context, dataDir string) (map[string]string, error) {
	out, err := runDeltaCLI(
		ctx, deltaCLIRequestTimeout, dataDir,
		"thread", "search", "--local", "-n", "all", "--json",
	)
	if err != nil {
		return nil, err
	}
	var response deltaSearchResponse
	if err := json.Unmarshal(out, &response); err != nil {
		return nil, fmt.Errorf("decoding delta thread search: %w", err)
	}
	repositories := make(map[string]string, len(response.Hits))
	for _, hit := range response.Hits {
		if hit.ID == "" || len(hit.Repositories) == 0 {
			continue
		}
		repositories[hit.ID] = hit.Repositories[0]
	}
	return repositories, nil
}

// deltaThreadTree reads the whole tree containing threadID, following the CLI
// cursor until every descendant row is collected.
func deltaThreadTree(
	ctx context.Context, dataDir, threadID string,
) (string, []deltaTreeRow, error) {
	var (
		rootID string
		rows   []deltaTreeRow
		cursor int
	)
	for page := 0; page < 1000; page++ {
		args := []string{"thread", "tree", "--json"}
		if cursor > 0 {
			args = append(args, "--cursor", fmt.Sprintf("%d", cursor))
		}
		// The thread ID is positional: terminate flags so an ID starting with a
		// dash cannot be read as an option.
		args = append(args, "--", threadID)
		out, err := runDeltaCLI(ctx, deltaCLIRequestTimeout, dataDir, args...)
		if err != nil {
			return "", nil, err
		}
		var result deltaTreePage
		if err := json.Unmarshal(out, &result); err != nil {
			return "", nil, fmt.Errorf("decoding delta thread tree: %w", err)
		}
		if rootID == "" {
			rootID = result.RootID
		}
		rows = append(rows, result.Threads...)
		if result.NextCursor == nil || *result.NextCursor <= cursor {
			return rootID, rows, nil
		}
		cursor = *result.NextCursor
	}
	return "", nil, fmt.Errorf("delta thread tree %s: cursor did not advance", threadID)
}

// deltaThreadTranscriptSummary reads the message boundaries of one thread. The
// watermark only needs the boundaries, so it asks for the summarize projection:
// unlike the messages projection (capped at twenty messages) it returns every
// boundary in one request, and unlike full it drops the raw per-message
// payloads, keeping only a rendered transcript alongside the boundaries.
func deltaThreadTranscriptSummary(
	ctx context.Context, dataDir, threadID string,
) (*deltaThreadTranscript, error) {
	out, err := runDeltaCLI(
		ctx, deltaCLIRequestTimeout, dataDir,
		"thread", "show", "--json", "--format", "summarize", "--", threadID,
	)
	if err != nil {
		return nil, err
	}
	var threads []deltaThreadTranscript
	if err := json.Unmarshal(out, &threads); err != nil {
		return nil, fmt.Errorf("decoding delta thread show: %w", err)
	}
	if len(threads) == 0 {
		// Membership comes from `thread list`, which still names this thread, so
		// an empty projection is a malformed answer rather than a deletion.
		return nil, fmt.Errorf("delta thread show %s: empty response", threadID)
	}
	return &threads[0], nil
}

// deltaWatchThread replays a thread's persisted transcript and returns its
// items. Delta streams persisted items first and then emits a live frame; the
// subscription is closed as soon as that frame arrives.
func deltaWatchThread(
	ctx context.Context, dataDir, threadID string,
) ([]deltaWatchItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithTimeout(ctx, deltaCLIWatchTimeout)
	defer cancel()

	watchArgs := []string{"thread", "watch", "--", threadID}
	if dataDir != "" {
		watchArgs = append([]string{"--database-dir", dataDir}, watchArgs...)
	}
	cmd := exec.CommandContext(runCtx, deltaCLIPath(), watchArgs...)
	cmd.Env = deltaCLIEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("delta thread watch: %w", err)
	}
	var stderr deltaCappedBuffer
	stderr.limit = 64 << 10
	cmd.Stderr = &stderr
	cmd.WaitDelay = deltaCLIWaitDelay
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("delta thread watch: %w", err)
	}

	items, err := readDeltaWatchStream(stdout, deltaCLIMaxOutputBytes)
	// The watch stays open after the replay, so stop it once the stream is no
	// longer needed. Killing and waiting before reading stderr also ends exec's
	// stderr copy goroutine: reading the buffer while that goroutine still
	// writes into it would be a data race.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: delta thread watch %s", errDeltaCLITimeout, threadID)
		}
		if message := strings.TrimSpace(string(stderr.Bytes())); message != "" {
			return nil, fmt.Errorf("delta thread watch %s: %w: %s", threadID, err, message)
		}
		return nil, fmt.Errorf("delta thread watch %s: %w", threadID, err)
	}
	return items, nil
}

// readDeltaWatchStream consumes JSONL watch lines until the live frame that
// marks the end of the persisted replay. maxBytes bounds the whole replay, so a
// thread whose transcript is larger than one buffered CLI response fails that
// source instead of growing the daemon's heap.
func readDeltaWatchStream(r io.Reader, maxBytes int) ([]deltaWatchItem, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), deltaWatchMaxLineBytes)
	var items []deltaWatchItem
	total := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		total += len(line)
		if total > maxBytes {
			return nil, fmt.Errorf(
				"delta watch replay exceeded %d bytes", maxBytes,
			)
		}
		var entry deltaWatchEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return nil, fmt.Errorf("decoding delta watch entry: %w", err)
		}
		switch entry.Type {
		case "item":
			if entry.Item != nil {
				items = append(items, *entry.Item)
			}
		case "live":
			return items, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("watch stream ended before the live frame")
}
