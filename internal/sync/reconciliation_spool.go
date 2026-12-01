package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"
	"sync"

	_ "github.com/mattn/go-sqlite3"

	"go.kenn.io/agentsview/internal/parser"
)

const (
	reconciliationPageSize            = 256
	maxReconciliationSourceStateBytes = 4096
)

type reconciliationCandidate struct {
	Provider       parser.AgentType
	Identity       string
	Path           string
	StoredPath     string
	MemberIdentity string
	WatchRoot      string
	Machine        string
	Project        string
	SourceState    parser.ReconciliationSourceState
	Preference1    int64
	Preference2    int64
	Preference3    int64
}

func (candidate reconciliationCandidate) Cursor() reconciliationCursor {
	return reconciliationCursor{
		Provider: candidate.Provider,
		Identity: candidate.Identity,
	}
}

type reconciliationCursor struct {
	Provider parser.AgentType
	Identity string
}

// ReconciliationMetrics reports the largest bounded batches retained while a
// watcher-forced reconciliation was running.
type ReconciliationMetrics struct {
	MaxSpoolPageRows             int
	MaxNonAuthoritativeScopeRows int
	MaxProviderBuffered          int
	MaxRehydratedSources         int
	MaxWorkerResults             int
	MaxPendingWrites             int
	ExcludedRemoteRoots          int
	GlobalLinkPasses             int
	MaxProviderRetainedBytes     int64
	SharedContainerScans         int
	OpenCodeSQLiteParses         int
	// CodexReplacementIndexBuilds counts uuid-to-path replacement index
	// builds during missing-path tombstoning. A streamed pass answers
	// replacement lookups from its discovery spool, so this stays zero;
	// only a spool-less pass builds the fallback index, at most once
	// regardless of how many Codex sources vanished.
	CodexReplacementIndexBuilds int
}

type reconciliationSpool struct {
	path string
	db   *sql.DB

	mu                 sync.Mutex
	closed             bool
	sealed             bool
	retainAlternatives bool
	lastAddWon         bool
	lastAddReplaced    reconciliationCandidate
	lastAddReplacedOK  bool
	metrics            ReconciliationMetrics
}

type reconciliationSpoolStore interface {
	RetainAlternatives()
	Add(context.Context, reconciliationCandidate) error
	AddNonAuthoritativeScopes(context.Context, []reconciliationSourceScope) error
	Candidate(context.Context, parser.AgentType, string) (reconciliationCandidate, bool, error)
	ContainsSource(context.Context, parser.AgentType, string) (bool, error)
	ContainsSourceIdentity(context.Context, parser.AgentType, string, string) (bool, error)
	HasNonAuthoritativeScopes(context.Context, parser.AgentType) (bool, error)
	ContainsNonAuthoritativeScope(context.Context, parser.AgentType, string) (bool, error)
	Page(context.Context, reconciliationCursor, int) ([]reconciliationCandidate, error)
	ReplaceVanished(context.Context, reconciliationCandidate) (reconciliationCandidate, bool, error)
	LastAddWon() bool
	LastAddReplaced() (reconciliationCandidate, bool)
	Metrics() ReconciliationMetrics
	CloseAndRemove(ctx context.Context) error
}

type reconciliationSourceScope struct {
	Provider parser.AgentType
	Path     string
	Subtree  bool
}

func (spool *reconciliationSpool) Candidate(
	ctx context.Context, provider parser.AgentType, identity string,
) (reconciliationCandidate, bool, error) {
	if err := spool.seal(ctx); err != nil {
		return reconciliationCandidate{}, false, err
	}
	var candidate reconciliationCandidate
	var providerName string
	err := spool.db.QueryRowContext(ctx, `
		SELECT provider, identity, path, stored_path, member_identity, watch_root, machine, project,
		       source_state_version, source_state, preference_1, preference_2, preference_3
		FROM candidates
		WHERE provider = ? AND identity = ?
	`, string(provider), identity).Scan(
		&providerName, &candidate.Identity, &candidate.Path, &candidate.StoredPath,
		&candidate.MemberIdentity,
		&candidate.WatchRoot, &candidate.Machine, &candidate.Project,
		&candidate.SourceState.Version, &candidate.SourceState.Payload,
		&candidate.Preference1, &candidate.Preference2,
		&candidate.Preference3,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return reconciliationCandidate{}, false, nil
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return reconciliationCandidate{}, false, ctxErr
		}
		return reconciliationCandidate{}, false, fmt.Errorf(
			"query reconciliation candidate: %w", err,
		)
	}
	candidate.Provider = parser.AgentType(providerName)
	return candidate, true, nil
}

func (spool *reconciliationSpool) ContainsSource(
	ctx context.Context, provider parser.AgentType, storedPath string,
) (bool, error) {
	if err := spool.seal(ctx); err != nil {
		return false, err
	}
	var found int
	err := spool.db.QueryRowContext(ctx, `
		SELECT 1
		FROM candidates
		WHERE provider = ? AND stored_path = ?
		LIMIT 1
	`, string(provider), storedPath).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, fmt.Errorf("query reconciliation source membership: %w", err)
	}
	return true, nil
}

func (spool *reconciliationSpool) ContainsSourceIdentity(
	ctx context.Context, provider parser.AgentType, storedPath, identity string,
) (bool, error) {
	if err := spool.seal(ctx); err != nil {
		return false, err
	}
	var found int
	err := spool.db.QueryRowContext(ctx, `
		SELECT 1
		FROM candidates
		WHERE provider = ? AND stored_path = ? AND member_identity = ?
		LIMIT 1
	`, string(provider), storedPath, identity).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, fmt.Errorf("query reconciliation source identity membership: %w", err)
	}
	return true, nil
}

func newReconciliationSpool(ctx context.Context, archivePath string) (*reconciliationSpool, error) {
	dir := filepath.Dir(archivePath)
	file, err := os.CreateTemp(dir, ".agentsview-reconcile-*.db")
	if err != nil {
		return nil, fmt.Errorf("create reconciliation spool: %w", err)
	}
	path := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("close reconciliation spool placeholder: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("secure reconciliation spool: %w", err)
	}

	dsn := sqliteScratchDSN(path)
	database, err := sql.Open("sqlite3", dsn)
	if err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("open reconciliation spool: %w", err)
	}
	database.SetMaxOpenConns(1)
	spool := &reconciliationSpool{path: path, db: database}
	if err := spool.initialize(ctx); err != nil {
		_ = spool.CloseAndRemove(ctx)
		return nil, err
	}
	return spool, nil
}

// sqliteScratchDSN reuses compiled SQL across a parse or reconciliation pass.
func sqliteScratchDSN(path string) string {
	var uri string
	switch {
	case windowsDrivePath(path):
		slashPath := "/" + strings.ReplaceAll(path, `\`, "/")
		uri = "file:" + (&url.URL{Path: slashPath}).EscapedPath()
	case strings.HasPrefix(path, `\\`):
		// SQLite rejects non-local file URI authorities unless built with
		// SQLITE_ALLOW_URI_AUTHORITY. The ordinary Windows filename preserves
		// UNC semantics without requiring that optional compile-time feature.
		uri = path
	default:
		uri = "file:" + (&url.URL{Path: path}).EscapedPath()
	}
	return uri + "?_stmt_cache_size=64"
}

func windowsDrivePath(path string) bool {
	if len(path) < 3 || path[1] != ':' || (path[2] != '\\' && path[2] != '/') {
		return false
	}
	return path[0] >= 'A' && path[0] <= 'Z' || path[0] >= 'a' && path[0] <= 'z'
}

func (spool *reconciliationSpool) initialize(ctx context.Context) error {
	_, err := spool.db.ExecContext(ctx, `
		PRAGMA busy_timeout = 5000;
		PRAGMA journal_mode = WAL;
		PRAGMA synchronous = NORMAL;
		PRAGMA temp_store = FILE;
		CREATE TABLE candidates (
			provider TEXT NOT NULL,
			identity TEXT NOT NULL,
			path TEXT NOT NULL,
			stored_path TEXT NOT NULL,
			member_identity TEXT NOT NULL,
			watch_root TEXT NOT NULL,
			machine TEXT NOT NULL,
			project TEXT NOT NULL,
			source_state_version INTEGER NOT NULL,
			source_state BLOB NOT NULL,
			preference_1 INTEGER NOT NULL,
			preference_2 INTEGER NOT NULL,
			preference_3 INTEGER NOT NULL,
			PRIMARY KEY (provider, identity)
		) WITHOUT ROWID;
		CREATE INDEX candidates_by_stored_path
			ON candidates(provider, stored_path, member_identity);
		CREATE TABLE alternatives AS SELECT * FROM candidates WHERE 0;
		CREATE INDEX alternatives_by_identity ON alternatives(provider, identity);
		CREATE TABLE non_authoritative_scopes (
			provider TEXT NOT NULL,
			path TEXT NOT NULL,
			subtree INTEGER NOT NULL,
			PRIMARY KEY (provider, path)
		) WITHOUT ROWID;
		BEGIN IMMEDIATE;
	`)
	if err != nil {
		return fmt.Errorf("initialize reconciliation spool: %w", err)
	}
	return nil
}

func (spool *reconciliationSpool) AddNonAuthoritativeScopes(
	ctx context.Context, scopes []reconciliationSourceScope,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(scopes) == 0 {
		return nil
	}
	if err := spool.seal(ctx); err != nil {
		return err
	}
	tx, err := spool.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin non-authoritative reconciliation scope batch: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, scope := range scopes {
		if scope.Provider == "" || scope.Path == "" {
			continue
		}
		path, err := reconciliationExclusionPath(ctx, scope.Path)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO non_authoritative_scopes(provider, path, subtree)
			VALUES (?, ?, ?)
			ON CONFLICT(provider, path) DO UPDATE
			SET subtree = MAX(subtree, excluded.subtree)
		`, string(scope.Provider), path, scope.Subtree); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("write non-authoritative reconciliation scope: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("commit non-authoritative reconciliation scopes: %w", err)
	}
	spool.mu.Lock()
	spool.metrics.MaxNonAuthoritativeScopeRows = max(
		spool.metrics.MaxNonAuthoritativeScopeRows, len(scopes),
	)
	spool.mu.Unlock()
	return nil
}

func (spool *reconciliationSpool) HasNonAuthoritativeScopes(
	ctx context.Context, provider parser.AgentType,
) (bool, error) {
	return spool.queryNonAuthoritativeScope(ctx, provider, "", false)
}

func (spool *reconciliationSpool) ContainsNonAuthoritativeScope(
	ctx context.Context, provider parser.AgentType, path string,
) (bool, error) {
	physical, err := reconciliationExclusionPath(ctx, path)
	if err != nil {
		return false, err
	}
	return spool.queryNonAuthoritativeScope(ctx, provider, physical, true)
}

func reconciliationExclusionPath(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if isWindowsPath(path) {
		return canonicalReconciliationPath(path), nil
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve reconciliation exclusion path %q: %w", path, err)
	}
	return canonicalReconciliationPath(absolute), nil
}

func (spool *reconciliationSpool) queryNonAuthoritativeScope(
	ctx context.Context, provider parser.AgentType, path string, exact bool,
) (bool, error) {
	if err := spool.seal(ctx); err != nil {
		return false, err
	}
	query := `
		SELECT 1 FROM non_authoritative_scopes
		WHERE provider = ? LIMIT 1
	`
	args := []any{string(provider)}
	if exact {
		query = `
			SELECT 1 FROM non_authoritative_scopes
			WHERE provider = ? AND path = ? LIMIT 1
		`
		args = append(args, path)
		var parents []string
		for current := path; ; {
			parent := pathpkg.Dir(current)
			if parent == current || parent == "." {
				break
			}
			parents = append(parents, "?")
			args = append(args, parent)
			current = parent
		}
		if len(parents) > 0 {
			query = `SELECT 1 FROM non_authoritative_scopes
				WHERE provider = ? AND (path = ? OR
				(subtree = 1 AND path IN (` + strings.Join(parents, ",") + `))) LIMIT 1`
		}
	}
	var found int
	err := spool.db.QueryRowContext(ctx, query, args...).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, fmt.Errorf("query non-authoritative reconciliation scope: %w", err)
	}
	return true, nil
}

func (spool *reconciliationSpool) Add(
	ctx context.Context, candidate reconciliationCandidate,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	spool.mu.Lock()
	sealed := spool.sealed
	spool.lastAddWon = false
	spool.lastAddReplaced = reconciliationCandidate{}
	spool.lastAddReplacedOK = false
	spool.mu.Unlock()
	if sealed {
		return errors.New("reconciliation spool is sealed")
	}
	stateVersion := candidate.SourceState.Version
	statePayload := candidate.SourceState.Payload
	if len(statePayload) > maxReconciliationSourceStateBytes {
		// State is an optimization. An oversized payload must not make the
		// authoritative reconciliation pass fail; omitting it makes rehydration
		// resolve the source's full fingerprint instead.
		stateVersion = 0
		statePayload = []byte{}
	} else if statePayload == nil {
		statePayload = []byte{}
	}
	var existing reconciliationCandidate
	err := spool.db.QueryRowContext(ctx, `
		SELECT path, preference_1, preference_2, preference_3
		FROM candidates WHERE provider = ? AND identity = ?
	`, string(candidate.Provider), candidate.Identity).Scan(
		&existing.Path, &existing.Preference1, &existing.Preference2,
		&existing.Preference3,
	)
	existed := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("check reconciliation candidate: %w", err)
	}
	if existed && spool.retainAlternatives {
		if err := spool.addAlternative(ctx, candidate, stateVersion, statePayload); err != nil {
			return err
		}
	}
	_, err = spool.db.ExecContext(ctx, `
		INSERT INTO candidates (
			provider, identity, path, stored_path, member_identity, watch_root, machine,
			project, source_state_version, source_state, preference_1, preference_2,
			preference_3
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(provider, identity) DO UPDATE SET
			path = excluded.path,
			stored_path = excluded.stored_path,
			member_identity = excluded.member_identity,
			watch_root = excluded.watch_root,
			machine = excluded.machine,
			project = excluded.project,
			source_state_version = excluded.source_state_version,
			source_state = excluded.source_state,
			preference_1 = excluded.preference_1,
			preference_2 = excluded.preference_2,
			preference_3 = excluded.preference_3
		WHERE excluded.preference_1 > candidates.preference_1
		   OR (excluded.preference_1 = candidates.preference_1
		       AND excluded.preference_2 > candidates.preference_2)
		   OR (excluded.preference_1 = candidates.preference_1
		       AND excluded.preference_2 = candidates.preference_2
		       AND excluded.preference_3 > candidates.preference_3)
		   OR (excluded.preference_1 = candidates.preference_1
		       AND excluded.preference_2 = candidates.preference_2
		       AND excluded.preference_3 = candidates.preference_3
		       AND excluded.path < candidates.path)
	`, string(candidate.Provider), candidate.Identity, candidate.Path,
		candidate.StoredPath, candidate.MemberIdentity,
		candidate.WatchRoot, candidate.Machine, candidate.Project,
		stateVersion, statePayload,
		candidate.Preference1, candidate.Preference2, candidate.Preference3)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("write reconciliation candidate: %w", err)
	}
	existing.Provider = candidate.Provider
	existing.Identity = candidate.Identity
	spool.mu.Lock()
	spool.lastAddWon = !existed
	spool.lastAddReplaced = existing
	spool.lastAddReplacedOK = existed && reconciliationCandidatePreferred(candidate, existing)
	spool.mu.Unlock()
	return nil
}

func (spool *reconciliationSpool) RetainAlternatives() {
	spool.retainAlternatives = true
}

func (spool *reconciliationSpool) addAlternative(ctx context.Context, candidate reconciliationCandidate, version uint8, payload []byte) error {
	_, err := spool.db.ExecContext(ctx, `
		INSERT INTO alternatives SELECT * FROM candidates WHERE provider = ? AND identity = ? AND NOT EXISTS (
			SELECT 1 FROM alternatives WHERE provider = ? AND identity = ? AND path = candidates.path
		);
	`, string(candidate.Provider), candidate.Identity, string(candidate.Provider), candidate.Identity)
	if err != nil {
		return err
	}
	_, err = spool.db.ExecContext(ctx, `INSERT INTO alternatives SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE NOT EXISTS (
		SELECT 1 FROM alternatives WHERE provider = ? AND identity = ? AND path = ?
	)`, string(candidate.Provider), candidate.Identity, candidate.Path, candidate.StoredPath, candidate.MemberIdentity,
		candidate.WatchRoot, candidate.Machine, candidate.Project, version, payload, candidate.Preference1,
		candidate.Preference2, candidate.Preference3, string(candidate.Provider), candidate.Identity, candidate.Path)
	return err
}

func (spool *reconciliationSpool) ReplaceVanished(ctx context.Context, vanished reconciliationCandidate) (reconciliationCandidate, bool, error) {
	if _, err := spool.db.ExecContext(ctx, `DELETE FROM alternatives WHERE provider = ? AND identity = ? AND path = ?`, string(vanished.Provider), vanished.Identity, vanished.Path); err != nil {
		return reconciliationCandidate{}, false, err
	}
	var candidate reconciliationCandidate
	var provider string
	err := spool.db.QueryRowContext(ctx, `SELECT provider, identity, path, stored_path, member_identity, watch_root, machine, project,
		source_state_version, source_state, preference_1, preference_2, preference_3 FROM alternatives
		WHERE provider = ? AND identity = ? ORDER BY preference_1 DESC, preference_2 DESC, preference_3 DESC, path LIMIT 1`, string(vanished.Provider), vanished.Identity).Scan(
		&provider, &candidate.Identity, &candidate.Path, &candidate.StoredPath, &candidate.MemberIdentity, &candidate.WatchRoot,
		&candidate.Machine, &candidate.Project, &candidate.SourceState.Version, &candidate.SourceState.Payload,
		&candidate.Preference1, &candidate.Preference2, &candidate.Preference3)
	if errors.Is(err, sql.ErrNoRows) {
		return candidate, false, nil
	}
	if err != nil {
		return candidate, false, err
	}
	candidate.Provider = parser.AgentType(provider)
	_, err = spool.db.ExecContext(ctx, `REPLACE INTO candidates SELECT * FROM alternatives WHERE provider = ? AND identity = ? AND path = ?`, provider, candidate.Identity, candidate.Path)
	return candidate, err == nil, err
}

func (spool *reconciliationSpool) LastAddWon() bool {
	spool.mu.Lock()
	defer spool.mu.Unlock()
	return spool.lastAddWon
}

func (spool *reconciliationSpool) LastAddReplaced() (reconciliationCandidate, bool) {
	spool.mu.Lock()
	defer spool.mu.Unlock()
	return spool.lastAddReplaced, spool.lastAddReplacedOK
}

func (spool *reconciliationSpool) Page(
	ctx context.Context, after reconciliationCursor, limit int,
) ([]reconciliationCandidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := spool.seal(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > reconciliationPageSize {
		limit = reconciliationPageSize
	}
	rows, err := spool.db.QueryContext(ctx, `
		SELECT provider, identity, path, stored_path, member_identity, watch_root, machine, project,
		       source_state_version, source_state, preference_1, preference_2, preference_3
		FROM candidates
		WHERE provider > ? OR (provider = ? AND identity > ?)
		ORDER BY provider, identity
		LIMIT ?
	`, string(after.Provider), string(after.Provider), after.Identity, limit)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("query reconciliation candidates: %w", err)
	}
	defer rows.Close()

	page := make([]reconciliationCandidate, 0, limit)
	for rows.Next() {
		var candidate reconciliationCandidate
		var provider string
		if err := rows.Scan(
			&provider, &candidate.Identity, &candidate.Path, &candidate.StoredPath,
			&candidate.MemberIdentity,
			&candidate.WatchRoot, &candidate.Machine, &candidate.Project,
			&candidate.SourceState.Version, &candidate.SourceState.Payload,
			&candidate.Preference1, &candidate.Preference2,
			&candidate.Preference3,
		); err != nil {
			return nil, fmt.Errorf("scan reconciliation candidate: %w", err)
		}
		candidate.Provider = parser.AgentType(provider)
		page = append(page, candidate)
	}
	if err := rows.Err(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("iterate reconciliation candidates: %w", err)
	}
	spool.mu.Lock()
	spool.metrics.MaxSpoolPageRows = max(spool.metrics.MaxSpoolPageRows, len(page))
	spool.mu.Unlock()
	return page, nil
}

func (spool *reconciliationSpool) seal(ctx context.Context) error {
	spool.mu.Lock()
	if spool.sealed {
		spool.mu.Unlock()
		return nil
	}
	spool.mu.Unlock()
	if _, err := spool.db.ExecContext(ctx, "COMMIT"); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("commit reconciliation candidates: %w", err)
	}
	spool.mu.Lock()
	spool.sealed = true
	spool.mu.Unlock()
	return nil
}

func (spool *reconciliationSpool) Metrics() ReconciliationMetrics {
	spool.mu.Lock()
	defer spool.mu.Unlock()
	return spool.metrics
}

func (spool *reconciliationSpool) closeDB(ctx context.Context) error {
	spool.mu.Lock()
	if spool.closed {
		spool.mu.Unlock()
		return nil
	}
	spool.closed = true
	sealed := spool.sealed
	spool.mu.Unlock()
	if !sealed {
		_, _ = spool.db.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	}
	return spool.db.Close()
}

func (spool *reconciliationSpool) CloseAndRemove(ctx context.Context) error {
	closeErr := spool.closeDB(ctx)
	var removeErr error
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(spool.path + suffix); err != nil &&
			!errors.Is(err, os.ErrNotExist) && removeErr == nil {
			removeErr = err
		}
	}
	return errors.Join(closeErr, removeErr)
}
