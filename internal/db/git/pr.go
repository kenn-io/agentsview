package git

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// PRResult holds pull-request counts for a window. Opened counts PRs created
// in [since, until]; Merged counts PRs merged in [since, until] regardless of
// when they were created.
type PRResult struct {
	Opened int
	Merged int
}

// AggregatePRs queries the `gh` CLI twice per repo — once for PRs created in
// the window, once for PRs merged in the window — and returns the counts.
//
// since/until are formatted into gh's `--search=created:SINCE..UNTIL` (and
// `merged:...`) range expressions. GitHub search treats `>=A..B` as malformed
// — the colon-and-double-dot range syntax already implies an inclusive
// closed window, so the bounds must be plain dates or RFC3339 timestamps.
// The repo argument sets the working directory for `gh` so it picks up the
// correct remote.
//
// When ghToken is empty this returns (nil, nil): the caller distinguishes
// "unknown — gh not configured" from a legitimate zero count. GH_TOKEN is
// injected via the exec environment so it never appears in argv or logs.
//
// Any failure to invoke `gh` or parse its output is surfaced as an error;
// callers should log and continue rather than fail the whole aggregation.
func AggregatePRs(
	ctx context.Context, repo, since, until, ghToken string,
) (*PRResult, error) {
	if ghToken == "" {
		return nil, nil
	}
	window := since + ".." + until
	opened, err := countPRs(ctx, repo, ghToken, []string{
		"pr", "list",
		"--state=all",
		"--author=@me",
		"--search=created:" + window,
		"--json", "state",
		"--limit", "500",
	})
	if err != nil {
		return nil, fmt.Errorf("gh pr list (opened) in %s: %w", repo, err)
	}
	merged, err := countPRs(ctx, repo, ghToken, []string{
		"pr", "list",
		"--state=merged",
		"--author=@me",
		"--search=merged:" + window,
		"--json", "state",
		"--limit", "500",
	})
	if err != nil {
		return nil, fmt.Errorf("gh pr list (merged) in %s: %w", repo, err)
	}
	return &PRResult{Opened: opened, Merged: merged}, nil
}

// countPRs runs `gh` with the given args inside repo and returns the length of
// the resulting JSON array. GH_TOKEN is set in the exec env (not argv) so it
// doesn't leak into process listings.
func countPRs(
	ctx context.Context, repo, ghToken string, args []string,
) (int, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Dir = repo
	cmd.Env = ghEnv(ghToken)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return 0, err
		}
		return 0, fmt.Errorf("%w: %s", err, msg)
	}
	var rows []struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &rows); err != nil {
		return 0, fmt.Errorf("parse gh json: %w", err)
	}
	return len(rows), nil
}

// ghEnv returns a copy of the current environment with GH_TOKEN set/overridden
// to the caller-provided token. Any existing GH_TOKEN is replaced so the
// parent process's credentials don't shadow the injected one.
func ghEnv(ghToken string) []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if strings.HasPrefix(kv, "GH_TOKEN=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GH_TOKEN="+ghToken)
	return env
}

// HeadBranchPR describes a PR and the time during which it was open.
type HeadBranchPR struct {
	URL        string
	Repository string
	Number     int
	CreatedAt  string
	Events     []PRStateEvent
}

// PRStateEvent records a close or reopen in a PR timeline.
type PRStateEvent struct {
	Event     string `json:"event"`
	CreatedAt string `json:"created_at"`
}

// OpenAt reports whether the PR was open at the given instant.
func (pr HeadBranchPR) OpenAt(at time.Time) bool {
	created, err := time.Parse(time.RFC3339Nano, pr.CreatedAt)
	if err != nil || created.After(at) {
		return false
	}
	open := true
	for _, event := range pr.Events {
		when, err := time.Parse(time.RFC3339Nano, event.CreatedAt)
		if err != nil || when.After(at) {
			continue
		}
		open = event.Event == "reopened"
	}
	return open
}

func decodePages[T any](data []byte, pages *[][]T) error {
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	for {
		var page []T
		err := json.UnmarshalDecode(dec, &page)
		if errors.Is(err, io.EOF) && len(*pages) > 0 {
			return nil
		}
		if err != nil {
			return err
		}
		if page == nil {
			return errors.New("invalid null page")
		}
		*pages = append(*pages, page)
	}
}

// HeadBranchPRs finds PRs in the pushed repository and its parent for a fork.
func HeadBranchPRs(ctx context.Context, host, repo, branch, token string, calls []time.Time) ([]HeadBranchPR, error) {
	if host != "github.com" {
		return nil, fmt.Errorf("unsupported GitHub host %q", host)
	}
	api := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "gh", append([]string{"api", "--hostname", host}, args...)...)
		cmd.Env = ghEnv(token)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("gh api: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
	out, err := api("repos/" + repo)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, fmt.Errorf("empty repository response")
	}
	var metadata struct {
		FullName string `json:"full_name"`
		Parent   *struct {
			FullName string `json:"full_name"`
		} `json:"parent"`
	}
	if err := json.Unmarshal(out, &metadata); err != nil {
		return nil, err
	}
	if !strings.EqualFold(metadata.FullName, repo) {
		return nil, fmt.Errorf("invalid repository response")
	}
	repos := []string{repo}
	if metadata.Parent != nil && metadata.Parent.FullName != "" && !strings.EqualFold(metadata.Parent.FullName, repo) {
		repos = append(repos, metadata.Parent.FullName)
	}
	owner, _, _ := strings.Cut(repo, "/")
	var result []HeadBranchPR
	for _, base := range repos {
		out, err := api("--method", "GET", "--paginate", "repos/"+base+"/pulls", "-f", "head="+owner+":"+branch, "-f", "state=all", "-f", "per_page=100")
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(out)) == 0 {
			return nil, fmt.Errorf("empty pull request response")
		}
		var pages [][]struct {
			URL       string  `json:"html_url"`
			Number    int     `json:"number"`
			CreatedAt string  `json:"created_at"`
			State     string  `json:"state"`
			ClosedAt  *string `json:"closed_at"`
			Head      struct {
				Ref  string `json:"ref"`
				Repo *struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"head"`
		}
		if err := decodePages(out, &pages); err != nil {
			return nil, err
		}
		for _, page := range pages {
			for _, pr := range page {
				if pr.Number <= 0 || pr.URL == "" || pr.Head.Ref == "" {
					return nil, fmt.Errorf("incomplete pull request response")
				}
				created, err := time.Parse(time.RFC3339Nano, pr.CreatedAt)
				if err != nil {
					return nil, fmt.Errorf("parse PR creation timestamp: %w", err)
				}
				if pr.Head.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, repo) || pr.Head.Ref != branch {
					continue
				}
				var closed time.Time
				if pr.State == "closed" && pr.ClosedAt != nil {
					closed, _ = time.Parse(time.RFC3339Nano, *pr.ClosedAt)
				}
				eligible := false
				for _, at := range calls {
					if !created.After(at) && (closed.IsZero() || closed.After(at)) {
						eligible = true
						break
					}
				}
				if !eligible {
					continue
				}
				endpoint := fmt.Sprintf("repos/%s/issues/%d/events", base, pr.Number)
				eventJSON, err := api("--paginate", endpoint, "-f", "per_page=100", "--method", "GET")
				if err != nil {
					return nil, err
				}
				var eventPages [][]PRStateEvent
				if err := decodePages(eventJSON, &eventPages); err != nil {
					return nil, fmt.Errorf("parse PR events: %w", err)
				}
				var events []PRStateEvent
				for _, page := range eventPages {
					for _, event := range page {
						if event.Event != "closed" && event.Event != "reopened" {
							continue
						}
						if _, err := time.Parse(time.RFC3339Nano, event.CreatedAt); err != nil {
							return nil, fmt.Errorf("parse PR event timestamp: %w", err)
						}
						events = append(events, event)
					}
				}
				slices.SortStableFunc(events, func(a, b PRStateEvent) int {
					ta, _ := time.Parse(time.RFC3339Nano, a.CreatedAt)
					tb, _ := time.Parse(time.RFC3339Nano, b.CreatedAt)
					return ta.Compare(tb)
				})
				result = append(result, HeadBranchPR{URL: pr.URL, Repository: base, Number: pr.Number, CreatedAt: pr.CreatedAt, Events: events})
			}
		}
	}
	return result, nil
}
