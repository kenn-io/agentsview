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
	if len(s) < minLen || len(s) > 63 || isSHALine(s) {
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

// CommitSubjectMatches reports whether a Git commit subject (%s) matches the
// subject line scraped from git commit stdout.
func CommitSubjectMatches(gitSubject, transcriptSubject string) bool {
	gs := strings.TrimSpace(gitSubject)
	ts := strings.TrimSpace(transcriptSubject)
	if gs == ts {
		return true
	}
	// PTY-captured shell output can wrap long commit summary lines, leaving
	// only the leading line in the transcript summary.
	return ts != "" && len(ts) >= 20 && strings.HasPrefix(gs, ts)
}

// ResolveCommitPrefixes resolves abbreviated commit hashes in repo to full
// 40-character SHA-1 or 64-character SHA-256 commit IDs, verifying each match
// against its recorded commit subject. Ambiguous or mismatched candidates are
// omitted rather than guessed.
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
	seenPrefix := make(map[string]struct{}, len(candidates))
	var prefixes []string
	for _, c := range candidates {
		prefix := strings.ToLower(strings.TrimSpace(c.ShortSHA))
		if !isHexPrefix(prefix, minPrefixLen) {
			continue
		}
		if _, ok := seenPrefix[prefix]; ok {
			continue
		}
		seenPrefix[prefix] = struct{}{}
		prefixes = append(prefixes, prefix)
	}
	if len(prefixes) == 0 {
		return nil, nil
	}
	slices.Sort(prefixes)

	runner := gitcmd.New()
	runner.StdoutLimit = 32 << 20

	prefixOIDs := make(map[string][]string, len(prefixes))
	allCommitOIDs := make(map[string]struct{}, len(prefixes))
	var ambiguous []string

	out, stderr, err := runCatFileBatchCheck(ctx, runner, repo, prefixes)
	if err != nil {
		return nil, fmt.Errorf("git cat-file batch-check: %w: %s", err, stderr)
	}
	lines := splitLines(string(out))
	if len(lines) != len(prefixes) {
		return nil, fmt.Errorf("git cat-file batch-check returned %d lines for %d prefixes", len(lines), len(prefixes))
	}
	for i, line := range lines {
		prefix := prefixes[i]
		oid, kind, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		switch kind {
		case "commit":
			if isSHALine(oid) {
				prefixOIDs[prefix] = []string{oid}
				allCommitOIDs[oid] = struct{}{}
			}
		case "ambiguous":
			ambiguous = append(ambiguous, prefix)
		}
	}

	if len(ambiguous) > 0 {
		disambigByPrefix := make(map[string][]string, len(ambiguous))
		seenDisambig := make(map[string]struct{})
		var disambigOIDs []string
		for _, prefix := range ambiguous {
			dOut, dErr, err := runner.Run(ctx, repo, nil, "rev-parse", "--disambiguate="+prefix)
			if err != nil {
				return nil, fmt.Errorf("git rev-parse --disambiguate: %w: %s", err, dErr)
			}
			for _, line := range splitLines(string(dOut)) {
				oid := strings.TrimSpace(line)
				if !isSHALine(oid) {
					continue
				}
				disambigByPrefix[prefix] = append(disambigByPrefix[prefix], oid)
				if _, ok := seenDisambig[oid]; !ok {
					seenDisambig[oid] = struct{}{}
					disambigOIDs = append(disambigOIDs, oid)
				}
			}
		}
		if len(disambigOIDs) > 0 {
			slices.Sort(disambigOIDs)
			checkOut, checkErr, err := runCatFileBatchCheck(ctx, runner, repo, disambigOIDs)
			if err != nil {
				return nil, fmt.Errorf("git cat-file disambiguate check: %w: %s", err, checkErr)
			}
			checkLines := splitLines(string(checkOut))
			if len(checkLines) != len(disambigOIDs) {
				return nil, fmt.Errorf("git cat-file disambiguate check returned %d lines for %d objects", len(checkLines), len(disambigOIDs))
			}
			isCommit := make(map[string]bool, len(disambigOIDs))
			for _, line := range checkLines {
				oid, kind, ok := strings.Cut(line, " ")
				if ok && kind == "commit" && isSHALine(oid) {
					isCommit[oid] = true
				}
			}
			for prefix, oids := range disambigByPrefix {
				for _, oid := range oids {
					if isCommit[oid] {
						prefixOIDs[prefix] = append(prefixOIDs[prefix], oid)
						allCommitOIDs[oid] = struct{}{}
					}
				}
			}
		}
	}

	if len(allCommitOIDs) == 0 {
		return nil, nil
	}

	oidList := make([]string, 0, len(allCommitOIDs))
	for oid := range allCommitOIDs {
		oidList = append(oidList, oid)
	}
	slices.Sort(oidList)

	var stdin bytes.Buffer
	for _, oid := range oidList {
		stdin.WriteString(oid)
		stdin.WriteByte('\n')
	}
	logOut, logErr, err := runner.Run(
		ctx, repo, &stdin,
		"log", "--no-walk=unsorted", "--encoding=UTF-8", "--no-show-signature",
		"--stdin", "--format=%H%x00%s%x00",
	)
	if err != nil {
		return nil, fmt.Errorf("git log resolve subjects: %w: %s", err, logErr)
	}

	subjectByOID := make(map[string]string, len(oidList))
	fields := strings.Split(string(logOut), "\x00")
	for len(fields) >= 2 {
		oid := strings.TrimSpace(fields[0])
		subject := fields[1]
		fields = fields[2:]
		if isSHALine(oid) {
			subjectByOID[oid] = subject
		}
	}

	resolved := make(map[CommitPrefixCandidate]string)
	for _, c := range candidates {
		prefix := strings.ToLower(strings.TrimSpace(c.ShortSHA))
		oids := prefixOIDs[prefix]
		if len(oids) == 0 {
			continue
		}
		var matched string
		matchCount := 0
		for _, oid := range oids {
			subject, ok := subjectByOID[oid]
			if !ok || !strings.HasPrefix(oid, prefix) {
				continue
			}
			if !CommitSubjectMatches(subject, c.Subject) {
				continue
			}
			matched = oid
			matchCount++
		}
		if matchCount == 1 {
			resolved[c] = matched
		}
	}
	return resolved, nil
}

func runCatFileBatchCheck(
	ctx context.Context,
	runner gitcmd.Runner,
	repo string,
	inputs []string,
) ([]byte, []byte, error) {
	var stdin bytes.Buffer
	for _, item := range inputs {
		stdin.WriteString(item)
		stdin.WriteByte('\n')
	}
	return runner.Run(ctx, repo, &stdin, "cat-file", "--batch-check=%(objectname) %(objecttype)")
}

func splitLines(s string) []string {
	s = strings.TrimRight(s, "\r\n")
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines
}
