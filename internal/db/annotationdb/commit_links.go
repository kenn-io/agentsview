package annotationdb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/db"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

const MaxCommitSHAs = 200

var ErrInvalidCommitSHA = errors.New("commit SHA must contain 7 to 64 hexadecimal characters")

var ErrInvalidCommitOrigin = errors.New("commit origin must be a valid Git remote URL or host/path")

var ErrCommitLinksUnavailable = errors.New("commit links are unavailable from this backend")

var commitSHARE = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// CommitLinkReader is the optional archive capability used by HTTP and CLI reads.
type CommitLinkReader interface {
	SessionCommitLinks(context.Context, string) (*SessionCommitList, error)
	CommitSessionLinks(context.Context, []string, string) (*CommitSessionList, error)
}

type SessionCommitList struct {
	Commits []db.CommitLink `json:"commits"`
}

type CommitSessionMatch struct {
	SHA   string          `json:"sha"`
	Links []db.CommitLink `json:"links"`
}

type CommitSessionList struct {
	Commits []CommitSessionMatch `json:"commits"`
}

// IsFullCommitSHA reports whether sha is a full 40-character SHA-1 or
// 64-character SHA-256 lowercase hexadecimal commit identifier.
func IsFullCommitSHA(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 {
		return false
	}
	for i := range len(sha) {
		c := sha[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// NormalizeCommitOrigin validates and normalizes a repository origin filter or
// stored remote URL into the canonical host/path identity used across archives.
// An empty string returns "", nil.
func NormalizeCommitOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if strings.Contains(raw, "://") {
		if normalized, ok := export.NormalizeGitRemote(raw); ok {
			return normalized, nil
		}
		return "", ErrInvalidCommitOrigin
	}
	// Validate an already-canonical host[:port]/path identity directly without
	// re-parsing it as a URL so decoded path characters (#, ?, spaces, @) and
	// non-default ports are preserved across repeated normalization.
	if normalized, matched, err := normalizeCanonicalCommitOrigin(raw); matched {
		return normalized, err
	}
	if strings.HasPrefix(raw, "[") {
		return "", ErrInvalidCommitOrigin
	}
	if normalized, ok := export.NormalizeGitRemote(raw); ok {
		return normalized, nil
	}
	return "", ErrInvalidCommitOrigin
}

func normalizeCanonicalCommitOrigin(raw string) (string, bool, error) {
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, ".") || strings.HasPrefix(raw, "~") ||
		strings.ContainsAny(raw, "\t\r\n\\") || hasControlChar(raw) {
		return "", false, nil
	}
	hostPort, repoPath, ok := strings.Cut(raw, "/")
	if !ok || hostPort == "" {
		return "", false, nil
	}
	canonHostPort, ok := normalizeCanonicalOriginHostPort(hostPort)
	if !ok {
		return "", false, nil
	}
	if repoPath == "" {
		return "", true, ErrInvalidCommitOrigin
	}
	for seg := range strings.SplitSeq(repoPath, "/") {
		if seg == "." || seg == ".." {
			return "", true, ErrInvalidCommitOrigin
		}
	}
	cleaned := path.Clean("/" + repoPath)
	cleaned = strings.Trim(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return "", true, ErrInvalidCommitOrigin
	}
	return canonHostPort + "/" + cleaned, true, nil
}

func normalizeCanonicalOriginHostPort(hostPort string) (string, bool) {
	if hostPort == "" || !utf8.ValidString(hostPort) ||
		strings.ContainsAny(hostPort, "@/?#%\\ \t\r\n") ||
		strings.HasSuffix(hostPort, ":") || hasControlChar(hostPort) {
		return "", false
	}
	u, err := url.Parse("https://" + hostPort)
	if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Host != hostPort {
		return "", false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "", false
	}
	port := u.Port()
	if strings.HasPrefix(hostPort, "[") {
		ip := net.ParseIP(host)
		if ip == nil || ip.To4() != nil {
			return "", false
		}
		canonHost := "[" + ip.String() + "]"
		if port != "" {
			return canonHost + ":" + port, true
		}
		return canonHost, true
	}
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		host = ip.String()
	} else {
		for label := range strings.SplitSeq(host, ".") {
			if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
				return "", false
			}
		}
	}
	if port != "" {
		return host + ":" + port, true
	}
	return host, true
}

func hasControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// StoreTrailerCommitLinks adds or updates one repository's trailer evidence.
// Existing evidence is retained; an empty result leaves it unchanged.
// The stored session_id is the trailer's agent:ID, independent of archive owners.
// It returns the number of inserted or changed trailer rows.
func (store *Annotation) StoreTrailerCommitLinks(ctx context.Context, repo, origin string, commits []gitlog.TrailerCommit) (int, error) {
	normOrigin := ""
	if normalized, err := NormalizeCommitOrigin(origin); err == nil {
		normOrigin = normalized
	}
	var stored int
	err := store.Update(ctx, func(tx *sql.Tx) error {
		changed := map[string]bool{}
		if store.ArchiveContent().UsageOnly() {
			commits = nil
		}
		for _, c := range commits {
			sha := strings.ToLower(strings.TrimSpace(c.SHA))
			if !IsFullCommitSHA(sha) {
				continue
			}
			for _, value := range c.Sessions {
				agent, _, ok := strings.Cut(value, ":")
				_, known := parser.AgentByPrefix(strings.TrimPrefix(agent+":", "claude:"))
				if !ok || !known {
					continue
				}
				result, err := tx.ExecContext(ctx, `INSERT INTO commit_trailers(session_id,sha,branch,subject,repository,origin,committed_at) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(session_id,sha) DO UPDATE SET branch=COALESCE(NULLIF(commit_trailers.branch,''),excluded.branch),subject=excluded.subject,repository=COALESCE(NULLIF(commit_trailers.repository,''),excluded.repository),origin=COALESCE(NULLIF(commit_trailers.origin,''),excluded.origin),committed_at=excluded.committed_at
 WHERE (commit_trailers.branch='' AND excluded.branch<>'') OR commit_trailers.subject<>excluded.subject OR (commit_trailers.repository='' AND excluded.repository<>'') OR (commit_trailers.origin='' AND excluded.origin<>'') OR commit_trailers.committed_at<>excluded.committed_at`, value, sha, c.Branch, c.Subject, repo, normOrigin, c.CommittedAt)
				if err != nil {
					return err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if n > 0 {
					stored += int(n)
					changed[value] = true
				}
			}
		}
		if len(changed) == 0 {
			return nil
		}
		identities := make([]string, 0, len(changed))
		for id := range changed {
			identities = append(identities, id)
		}
		owners, err := db.TrailerIdentityOwners(identities)
		if err != nil {
			return err
		}
		// Trailer changes can arrive without a transcript write. Advance the same
		// session cursor that makes transcript changes eligible for mirror pushes.
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id IN (SELECT value FROM json_each(?))`, owners)
		return err
	})
	if err != nil {
		return 0, err
	}
	return stored, nil
}

type TrailerRepository struct{ Machine, Cwd string }

func (store *Annotation) TrailerRepositories(ctx context.Context) ([]TrailerRepository, error) {
	rows, err := store.Reader().QueryContext(ctx, `SELECT DISTINCT machine,cwd FROM sessions WHERE cwd<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var repos []TrailerRepository
	for rows.Next() {
		var r TrailerRepository
		if err := rows.Scan(&r.Machine, &r.Cwd); err != nil {
			return nil, err
		}
		repos = append(repos, r)
	}
	return repos, rows.Err()
}

func readCommitLinks(ctx context.Context, tx *sql.Tx, owners, where string, args ...any) ([]db.CommitLink, error) {
	rows, err := db.SessionCommitLinkRows(ctx, tx, owners, where, args...)
	if err != nil {
		return nil, err
	}
	links := make([]db.CommitLink, 0, len(rows))
	for _, r := range rows {
		l := r.CommitLink
		if !l.Missing && r.TurnOrdinal != nil {
			l.Turn = &db.CommitTurn{Heuristic: l.Source == "trailer", Ordinal: *r.TurnOrdinal, Text: r.TurnText}
		}
		links = append(links, l)
	}
	return links, nil
}

func (store *Annotation) SessionCommitLinks(ctx context.Context, id string) (*SessionCommitList, error) {
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	identities, err := json.Marshal(db.SessionTrailerIdentities(id))
	if err != nil {
		return nil, err
	}
	owners, err := db.ResolveTrailerOwners(ctx, tx, `session_id IN (SELECT value FROM json_each(?))`, string(identities))
	if err != nil {
		return nil, err
	}
	links, err := readCommitLinks(ctx, tx, owners, "l.session_id=?", id)
	if err != nil {
		return nil, err
	}
	return &SessionCommitList{Commits: links}, tx.Commit()
}

func (store *Annotation) CommitSessionLinks(ctx context.Context, shas []string, origin string) (*CommitSessionList, error) {
	queries, err := NormalizeCommitSHAs(shas)
	if err != nil {
		return nil, err
	}
	normOrigin, err := NormalizeCommitOrigin(origin)
	if err != nil {
		return nil, err
	}
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	out := &CommitSessionList{Commits: make([]CommitSessionMatch, 0, len(shas))}
	for _, q := range queries {
		var shaFilter string
		var args []any
		if IsFullCommitSHA(q) {
			shaFilter = "sha=?"
			args = []any{q}
		} else {
			shaFilter = "(sha>=? AND sha<?)"
			args = []any{q, q + "g"}
		}
		owners, err := db.ResolveTrailerOwners(ctx, tx, shaFilter, args...)
		if err != nil {
			return nil, err
		}
		where := strings.ReplaceAll(shaFilter, "sha", "l.sha")
		readArgs := slices.Clone(args)
		if normOrigin != "" {
			where += " AND l.origin=?"
			readArgs = append(readArgs, normOrigin)
		}
		links, err := readCommitLinks(ctx, tx, owners, where, readArgs...)
		if err != nil {
			return nil, err
		}
		MarkCommitAmbiguity(links)
		out.Commits = append(out.Commits, CommitSessionMatch{SHA: q, Links: links})
	}
	return out, tx.Commit()
}

// NormalizeCommitSHAs validates and lowercases lookup queries.
func NormalizeCommitSHAs(shas []string) ([]string, error) {
	if len(shas) == 0 || len(shas) > MaxCommitSHAs {
		return nil, fmt.Errorf("provide 1 to %d commit SHAs: %w", MaxCommitSHAs, ErrInvalidCommitSHA)
	}
	queries := make([]string, len(shas))
	for i, sha := range shas {
		queries[i] = strings.ToLower(sha)
		if !commitSHARE.MatchString(queries[i]) {
			return nil, ErrInvalidCommitSHA
		}
	}
	return queries, nil
}

// MarkCommitAmbiguity marks matches that span more than one full commit ID.
func MarkCommitAmbiguity(links []db.CommitLink) {
	if len(links) < 2 {
		for i := range links {
			links[i].Ambiguous = false
		}
		return
	}
	first := links[0].SHA
	ambiguous := false
	for _, link := range links[1:] {
		if link.SHA != first {
			ambiguous = true
			break
		}
	}
	for i := range links {
		links[i].Ambiguous = ambiguous
	}
}

func (store *Annotation) SessionCommitLinkRows(ctx context.Context, id string) ([]db.CommitLinkRow, error) {
	rows, err := store.SessionCommitLinkRowsBySession(ctx, []string{id})
	return rows[id], err
}

// SessionCommitLinkRowsBySession reads mirror links in one archive snapshot.
func (store *Annotation) SessionCommitLinkRowsBySession(ctx context.Context, ids []string) (map[string][]db.CommitLinkRow, error) {
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var identities []string
	for _, id := range ids {
		identities = append(identities, db.SessionTrailerIdentities(id)...)
	}
	encoded, err := json.Marshal(identities)
	if err != nil {
		return nil, err
	}
	owners, err := db.ResolveTrailerOwners(ctx, tx, `session_id IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return nil, err
	}
	selected, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := db.SessionCommitLinkRows(ctx, tx, owners, `l.session_id IN (SELECT value FROM json_each(?))`, string(selected))
	if err != nil {
		return nil, err
	}
	out := make(map[string][]db.CommitLinkRow)
	for _, row := range rows {
		out[row.SessionID] = append(out[row.SessionID], row)
	}
	return out, tx.Commit()
}

// ListScopedCommitLinkRows returns live commit links for all sessions matching
// the project filter scope, keyed by session ID.
func (store *Annotation) ListScopedCommitLinkRows(
	ctx context.Context, projects, excludeProjects []string,
) (map[string][]db.CommitLinkRow, error) {
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	owners, err := db.ResolveTrailerOwners(ctx, tx, "1=1")
	if err != nil {
		return nil, err
	}
	where := "s.id IS NOT NULL"
	projWhere, args := db.ProjectScopeWhere("s.project", projects, excludeProjects)
	if projWhere != "" {
		where += " AND " + projWhere
	}
	rows, err := db.SessionCommitLinkRows(ctx, tx, owners, where, args...)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]db.CommitLinkRow)
	for _, row := range rows {
		out[row.SessionID] = append(out[row.SessionID], row)
	}
	return out, tx.Commit()
}

// RetainedCommitLinkRows returns links whose sessions were permanently deleted.
func (store *Annotation) RetainedCommitLinkRows(ctx context.Context) ([]db.CommitLinkRow, error) {
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	owners, err := db.ResolveTrailerOwners(ctx, tx, "1=1")
	if err != nil {
		return nil, err
	}
	rows, err := db.SessionCommitLinkRows(ctx, tx, owners, "s.id IS NULL")
	if err != nil {
		return nil, err
	}
	return rows, tx.Commit()
}
