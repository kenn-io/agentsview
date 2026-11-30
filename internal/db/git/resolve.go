package git

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	gitcmd "go.kenn.io/kit/git/cmd"
)

// CommitPrefixCandidate identifies a transcript-recorded abbreviated commit hash
// and its printed commit subject line.
type CommitPrefixCandidate struct {
	ShortSHA string
	Subject  string
}

func isHexPrefix(s string, minLen int) bool {
	if len(s) < minLen || len(s) > 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ObjectFormat reports the repository's Git object hash format ("sha1" or "sha256").
func ObjectFormat(ctx context.Context, repo string) (string, error) {
	runner := gitcmd.New()
	out, stderr, err := runner.Run(ctx, repo, nil, "rev-parse", "--show-object-format")
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-object-format: %w: %s", err, stderr)
	}
	return strings.TrimSpace(string(out)), nil
}

// CommitSubjectMatches reports whether a Git commit subject (%s) matches the
// subject line scraped from git commit stdout.
func CommitSubjectMatches(gitSubject, transcriptSubject string) bool {
	gs := strings.TrimSpace(gitSubject)
	ts := strings.TrimSpace(transcriptSubject)
	return gs == ts || (len(ts) >= 20 && strings.HasPrefix(gs, ts))
}

// ResolveCommitPrefixes resolves unambiguous abbreviated commit hashes in repo
// to full 40-character SHA-1 or 64-character SHA-256 commit IDs, verifying each
// match against its recorded commit subject. Missing, ambiguous, non-commit, or
// subject-mismatched candidates are omitted.
func ResolveCommitPrefixes(
	ctx context.Context,
	repo string,
	candidates []CommitPrefixCandidate,
) (map[CommitPrefixCandidate]string, error) {
	return resolveCommitPrefixes(ctx, repo, candidates, 7)
}

func resolveCommitPrefixes(
	ctx context.Context,
	repo string,
	candidates []CommitPrefixCandidate,
	minPrefixLen int,
) (map[CommitPrefixCandidate]string, error) {
	seen := make(map[string]struct{}, len(candidates))
	var prefixes []string
	for _, c := range candidates {
		prefix := strings.ToLower(strings.TrimSpace(c.ShortSHA))
		if !isHexPrefix(prefix, minPrefixLen) {
			continue
		}
		if _, ok := seen[prefix]; !ok {
			seen[prefix] = struct{}{}
			prefixes = append(prefixes, prefix)
		}
	}
	if len(prefixes) == 0 {
		return nil, nil
	}
	slices.Sort(prefixes)

	runner := gitcmd.New()
	runner.StdoutLimit = 32 << 20

	var checkIn bytes.Buffer
	for _, p := range prefixes {
		checkIn.WriteString(p)
		checkIn.WriteByte('\n')
	}
	out, stderr, err := runner.Run(ctx, repo, &checkIn, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, fmt.Errorf("git cat-file batch-check: %w: %s", err, stderr)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\r\n"), "\n")
	if len(lines) != len(prefixes) {
		return nil, fmt.Errorf("git cat-file batch-check returned %d lines for %d prefixes", len(lines), len(prefixes))
	}

	prefixOID := make(map[string]string, len(prefixes))
	oidSet := make(map[string]struct{}, len(prefixes))
	for i, line := range lines {
		oid, kind, ok := strings.Cut(strings.TrimSuffix(line, "\r"), " ")
		if ok && kind == "commit" && isSHALine(oid) {
			prefixOID[prefixes[i]] = oid
			oidSet[oid] = struct{}{}
		}
	}
	if len(oidSet) == 0 {
		return nil, nil
	}

	oids := make([]string, 0, len(oidSet))
	for oid := range oidSet {
		oids = append(oids, oid)
	}
	slices.Sort(oids)

	var logIn bytes.Buffer
	for _, oid := range oids {
		logIn.WriteString(oid)
		logIn.WriteByte('\n')
	}
	logOut, logErr, err := runner.Run(
		ctx, repo, &logIn,
		"log", "--no-walk=unsorted", "--encoding=UTF-8", "--no-show-signature",
		"--stdin", "--format=%H%x00%s%x00",
	)
	if err != nil {
		return nil, fmt.Errorf("git log resolve subjects: %w: %s", err, logErr)
	}

	subjectByOID := make(map[string]string, len(oids))
	fields := strings.Split(string(logOut), "\x00")
	for len(fields) >= 2 {
		oid := strings.TrimSpace(fields[0])
		if isSHALine(oid) {
			subjectByOID[oid] = fields[1]
		}
		fields = fields[2:]
	}

	resolved := make(map[CommitPrefixCandidate]string)
	for _, c := range candidates {
		prefix := strings.ToLower(strings.TrimSpace(c.ShortSHA))
		oid, ok := prefixOID[prefix]
		if !ok || !strings.HasPrefix(oid, prefix) {
			continue
		}
		if subject, ok := subjectByOID[oid]; ok && CommitSubjectMatches(subject, c.Subject) {
			resolved[c] = oid
		}
	}
	return resolved, nil
}
