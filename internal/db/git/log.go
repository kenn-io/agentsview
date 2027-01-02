package git

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	gitcmd "go.kenn.io/kit/git/cmd"
)

// LogResult aggregates author-filtered counts from `git log --numstat` output.
type LogResult struct {
	Commits      int
	LOCAdded     int
	LOCRemoved   int
	FilesChanged int
}

// AggregateLog runs `git log --numstat` filtered by author and window and
// counts each commit reachable from local branches once.
//
// The since/until timestamps should be RFC3339 strings; git accepts them
// directly via `--since`/`--until`. LOC counts from binary files (which
// numstat represents as `-\t-\t<path>`) are skipped, but the file still
// counts toward FilesChanged.
//
// If the window is empty or the author matches nothing, a zero-valued
// LogResult is returned with no error. Exec failures (bad repo path, git
// missing from PATH) are surfaced as errors.
func AggregateLog(
	ctx context.Context, repo, authorEmail, since, until string,
) (LogResult, error) {
	commits, err := logCommits(ctx, repo, authorEmail, since, until)
	return AggregateCommits(commits, make(map[string]struct{})), err
}

func logCommits(ctx context.Context, repo, authorEmail, since, until string) (map[string]LogResult, error) {
	out, err := runLog(ctx, repo, nil, "--format=%H", "--branches",
		"--since="+since, "--until="+until,
		"--fixed-strings", "--author=<"+authorEmail+">")
	if err != nil {
		return nil, err
	}
	commits := make(map[string]LogResult)
	// No batches for an empty list: Git would default to HEAD.
	batches := slices.Collect(slices.Chunk(strings.Fields(string(out)), 200))
	var mu sync.Mutex
	var firstErr error
	ForEachCheckout(len(batches), func(i int) {
		mu.Lock()
		failed := firstErr != nil
		mu.Unlock()
		if failed {
			return
		}
		counts, err := countBatch(ctx, repo, batches[i])
		mu.Lock()
		defer mu.Unlock()
		firstErr = cmp.Or(firstErr, err)
		maps.Copy(commits, counts)
	})
	if firstErr != nil {
		return nil, firstErr
	}
	return commits, nil
}

// Share the limit across repositories and concurrent reports.
var countSlots = make(chan struct{}, 8)

func countBatch(ctx context.Context, repo string, ids []string) (map[string]LogResult, error) {
	select {
	case countSlots <- struct{}{}:
		defer func() { <-countSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	input := strings.NewReader(strings.Join(ids, "\n") + "\n")
	out, err := runLog(ctx, repo, input, "--format=%H", "--no-walk=unsorted", "--stdin", "--numstat")
	if err != nil {
		return nil, err
	}
	return parseCommitNumstat(out), nil
}

func runLog(ctx context.Context, repo string, input io.Reader, args ...string) ([]byte, error) {
	runner := gitcmd.New()
	runner.NullGlobalConfig = false
	out, stderr, err := runner.Run(ctx, repo, input, append([]string{"log", "--no-show-signature"}, args...)...)
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			return nil, fmt.Errorf("git log in %s: %w", repo, err)
		}
		return nil, fmt.Errorf(
			"git log in %s: %w: %s", repo, err, msg,
		)
	}
	return out, nil
}

// parseNumstat walks `git log --numstat --format=%H` output and aggregates
// commit/LOC/file totals. The format emits a SHA line, a blank line, then
// zero or more numstat lines per commit:
//
//	<40-hex-sha>
//
//	<added>\t<removed>\t<path>
//	-\t-\t<binary-path>
func parseNumstat(out []byte) LogResult {
	return AggregateCommits(parseCommitNumstat(out), make(map[string]struct{}))
}

func parseCommitNumstat(out []byte) map[string]LogResult {
	commits := make(map[string]LogResult)
	var sha string
	scanner := bufio.NewScanner(bytes.NewReader(out))
	// Allow long paths; 1 MiB is generous but keeps a hard ceiling.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		if isSHALine(line) {
			sha = line
			commits[sha] = LogResult{Commits: 1}
			continue
		}
		added, removed, ok := parseNumstatLine(line)
		if !ok || sha == "" {
			continue
		}
		result := commits[sha]
		result.FilesChanged++
		result.LOCAdded += added
		result.LOCRemoved += removed
		commits[sha] = result
	}
	return commits
}

// AggregateCommits counts only commits new to this report.
func AggregateCommits(commits map[string]LogResult, seen map[string]struct{}) LogResult {
	var total LogResult
	for sha, result := range commits {
		if _, ok := seen[sha]; ok {
			continue
		}
		seen[sha] = struct{}{}
		total.Commits += result.Commits
		total.LOCAdded += result.LOCAdded
		total.LOCRemoved += result.LOCRemoved
		total.FilesChanged += result.FilesChanged
	}
	return total
}

// isSHALine reports whether s is a full lowercase hex SHA-1 or SHA-256 hash,
// as emitted by `--format=%H`.
func isSHALine(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}

// parseNumstatLine parses a single `added\tremoved\tpath` numstat row.
// Binary files use "-" for both counts; we treat those as zero LOC but
// still return ok=true so the file is counted.
func parseNumstatLine(line string) (added, removed int, ok bool) {
	parts := strings.SplitN(line, "\t", 3)
	if len(parts) < 3 {
		return 0, 0, false
	}
	added, err := parseNumstatCount(parts[0])
	if err != nil {
		return 0, 0, false
	}
	removed, err = parseNumstatCount(parts[1])
	if err != nil {
		return 0, 0, false
	}
	return added, removed, true
}

// parseNumstatCount returns 0 for the binary marker "-" and parses digits
// otherwise. Anything else is a parse error so the caller can reject the line.
func parseNumstatCount(s string) (int, error) {
	if s == "-" {
		return 0, nil
	}
	return strconv.Atoi(s)
}

// CommonDir returns the directory shared by linked worktrees, or "" on failure.
func CommonDir(ctx context.Context, repo string) string {
	ctx, cancel := context.WithTimeout(ctx, gitDiscoveryTimeout)
	defer cancel()
	runner := gitcmd.New()
	out, err := runner.Output(ctx, repo, "rev-parse", "--git-common-dir")
	dir := strings.TrimSuffix(string(out), "\n")
	if err != nil || dir == "" {
		return ""
	}
	if !filepath.IsAbs(dir) {
		return filepath.Join(repo, dir)
	}
	return filepath.Clean(dir)
}

// AuthorEmail returns `git config user.email` run from inside the repo,
// falling back to the global config. Returns "" if neither is set or git
// is not available.
func AuthorEmail(ctx context.Context, repo string) string {
	localRunner := gitcmd.New()
	localRunner.NullGlobalConfig = false
	out, err := localRunner.Output(ctx, repo, "config", "user.email")
	if err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			return v
		}
	}

	globalRunner := gitcmd.New()
	globalRunner.NullGlobalConfig = false
	out, err = globalRunner.Output(ctx, "", "config", "--global", "user.email")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
