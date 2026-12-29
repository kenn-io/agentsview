package exportdb

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

const (
	sessionExportOrder   = "last_activity_at DESC, id ASC"
	sessionExportIDOrder = "id ASC"
)

// sessionExportBulkUsageMinRows is the row count above which an --all export
// loads the whole usage-cache rollup zone instead of per-session chunks.
const sessionExportBulkUsageMinRows = 4000

// sessionExportChunkedUsageCost is roughly how many cached sessions the
// whole-zone rollup load reads in the time a chunked load reads one session.
// Tests lower it to reach the chunked path on small fixtures.
var sessionExportChunkedUsageCost = 4

const (
	sessionExportActivityTable = "_export_activity_sort"
	sessionExportActivityIndex = "_export_activity_sort_order"
)

type sessionExportActivitySource struct {
	materialized bool
	where        string
	args         []any
	observe      func(string, []any)
	cache        *sessionExportTxCache
}

type sessionExportTxCache struct {
	identity        projectdb.ExportArchiveIdentity
	identityLoaded  bool
	ids             db.MachineIdentities
	idsLoaded       bool
	pricingRows     []export.EffectivePricingRow
	pricingDigest   string
	pricingLoaded   bool
	rateMemo        *usagedb.UsageRateMemo
	usageCache      *sessionExportUsageCache
	usageCachePin   *sessionExportUsageCachePin
	usageCacheTried bool
	bulkUsageCache  *sessionExportBulkUsageCache
	worktrees       map[string]map[string]sessionExportWorktreeValue
	worktreesLoaded bool
	projectRefMemo  map[export.ProjectIdentityObservation]export.ProjectReference
	allPages        bool
}

func (c *sessionExportTxCache) close() {
	if c == nil {
		return
	}
	c.usageCachePin.close()
	c.usageCachePin = nil
	if c.usageCache != nil {
		c.usageCache.Close()
		c.usageCache = nil
	}
}

type sessionExportWorktreeValue struct {
	name     string
	rootPath string
}

type sessionExportOrderedEntry struct {
	id               string
	lastActivityAt   string
	lastActivitySort float64
}

var (
	ErrSessionExportCursorReset    = errors.New("session export cursor reset required")
	ErrSessionExportCursorConflict = errors.New("session export cursor conflict")
)

type SessionExportOptions struct {
	SchemaVersion int
	Filter        db.SessionFilter
	StartFolders  bool
	Locality      bool
	Cursor        string
	// UseCursorFilter resumes with the cursor's embedded filter instead of
	// requiring Filter to repeat it. CLI callers set this after flag validation.
	UseCursorFilter bool
	Limit           int
	Format          string
	// Fields lists the row fields the caller writes, in output order; nil
	// writes the default schema. The export skips loading usage, plan
	// usage, project, and assistant-count data for fields left out, and a
	// field list sets StartFolders and Locality from its own entries.
	Fields []string
}

type SessionExportResult struct {
	SchemaVersion int                               `json:"schema_version"`
	ArchiveID     string                            `json:"archive_id"`
	DatabaseID    string                            `json:"database_id"`
	Rows          []SessionSummaryRow               `json:"rows"`
	NextCursor    string                            `json:"next_cursor,omitempty"`
	Pricing       *export.PricingBlock              `json:"pricing,omitempty"`
	Projects      map[string]export.ProjectMapEntry `json:"projects"`
}

type SessionSummaryRow struct {
	ID                    string                       `json:"id"`
	TranscriptRevision    string                       `json:"transcript_revision"`
	LocalModifiedAt       *string                      `json:"local_modified_at"`
	Project               string                       `json:"-"`
	ProjectReference      export.ProjectReference      `json:"project"`
	Machine               string                       `json:"-"`
	Agent                 string                       `json:"agent"`
	Cwd                   string                       `json:"-"`
	StartFolder           string                       `json:"start_folder,omitempty"`
	ProjectRoot           string                       `json:"project_root,omitempty"`
	Locality              string                       `json:"locality,omitempty"`
	GitBranch             string                       `json:"-"`
	StartedAt             *string                      `json:"started_at"`
	EndedAt               *string                      `json:"ended_at"`
	LastActivityAt        string                       `json:"last_activity_at"`
	DurationSeconds       *int64                       `json:"duration_seconds"`
	MessageCount          int                          `json:"message_count"`
	UserMessageCount      int                          `json:"user_message_count"`
	AssistantMessageCount int                          `json:"assistant_message_count"`
	TurnCount             int                          `json:"turn_count"`
	Classification        export.SessionClassification `json:"classification"`
	IsAutomated           bool                         `json:"is_automated"`
	ModelUsage            *usagedb.SessionModelUsage   `json:"model_usage"`
	ParentSessionID       *string                      `json:"parent_session_id"`
	RelationshipType      *string                      `json:"relationship_type"`
	Worktree              *SessionExportWorktree       `json:"-"`
	TotalOutputTokens     int                          `json:"total_output_tokens"`
	PeakContextTokens     int                          `json:"peak_context_tokens"`
	HasTotalOutputTokens  bool                         `json:"has_total_output_tokens"`
	HasPeakContextTokens  bool                         `json:"has_peak_context_tokens"`
	// PlanUsage and CaptureCoverage are the session's codex-cloud plan
	// usage and live capture coverage. A session with only plan usage has
	// no model_usage, so it exports no token or cost figures.
	PlanUsage        *db.PlanUsageView       `json:"plan_usage,omitempty"`
	CaptureCoverage  *db.CaptureCoverageView `json:"capture_coverage,omitempty"`
	lastActivitySort float64
	syncMarker       string
}

type SessionExportWorktree struct {
	Name     *string `json:"name"`
	RootPath *string `json:"root_path"`
}

type sessionExportCursorPayload struct {
	SchemaVersion    int                        `json:"schema_version,omitzero"`
	DatabaseID       string                     `json:"database_id"`
	Filters          sessionExportCursorFilters `json:"filters"`
	Order            string                     `json:"order"`
	Watermark        string                     `json:"watermark"`
	WatermarkSort    float64                    `json:"watermark_sort,omitempty"`
	LastActivityAt   string                     `json:"last_activity_at"`
	LastActivitySort float64                    `json:"last_activity_sort,omitempty"`
	LastID           string                     `json:"last_id"`
	Limit            int                        `json:"limit"`
	SnapshotCount    int                        `json:"snapshot_count,omitempty"`
	SnapshotDigest   string                     `json:"snapshot_digest,omitempty"`
	PrefixCount      int                        `json:"prefix_count,omitempty"`
	PrefixDigest     string                     `json:"prefix_digest,omitempty"`
}

type sessionExportCursorFilters struct {
	Project              string   `json:"project,omitempty"`
	ExcludeProject       string   `json:"exclude_project,omitempty"`
	Machine              string   `json:"machine,omitempty"`
	StartFolders         []string `json:"start_folders,omitempty"`
	GitBranch            string   `json:"git_branch,omitempty"`
	Agent                string   `json:"agent,omitempty"`
	Date                 string   `json:"date,omitempty"`
	DateFrom             string   `json:"date_from,omitempty"`
	DateTo               string   `json:"date_to,omitempty"`
	Timezone             string   `json:"timezone,omitempty"`
	ActiveSince          string   `json:"active_since,omitempty"`
	MinMessages          int      `json:"min_messages,omitempty"`
	MaxMessages          int      `json:"max_messages,omitempty"`
	MinUserMessages      int      `json:"min_user_messages,omitempty"`
	ExcludeOneShot       bool     `json:"exclude_one_shot,omitempty"`
	ExcludeAutomated     bool     `json:"exclude_automated,omitempty"`
	AutomatedScope       string   `json:"automated_scope,omitempty"`
	IncludeChildren      bool     `json:"include_children,omitempty"`
	IncludeOrphans       bool     `json:"include_orphans,omitempty"`
	Outcome              []string `json:"outcome,omitempty"`
	HealthGrade          []string `json:"health_grade,omitempty"`
	MinToolFailures      *int     `json:"min_tool_failures,omitempty"`
	HasSecret            bool     `json:"has_secret,omitempty"`
	Starred              bool     `json:"starred,omitempty"`
	SecretsRulesVersions []string `json:"secrets_rules_versions,omitempty"`
	Termination          string   `json:"termination,omitempty"`
}

// ExportSessionSummaries returns content-free session summary rows from the
// local SQLite archive. It intentionally does not live on Store because export
// cursors are archive-bound and include the SQLite database identity.
func (store *Export) ExportSessionSummaries(
	ctx context.Context, opts SessionExportOptions,
) (SessionExportResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tx, pin, err := store.beginSessionExportSnapshot(ctx, opts.wants("model_usage"))
	if err != nil {
		return SessionExportResult{}, fmt.Errorf(
			"starting session export snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	txCache := &sessionExportTxCache{usageCachePin: pin}
	defer txCache.close()
	result, err := store.exportSessionSummariesTx(
		ctx, tx, opts, true, sessionExportActivitySource{cache: txCache},
	)
	if err != nil {
		return SessionExportResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return SessionExportResult{}, fmt.Errorf(
			"committing session export snapshot: %w", err)
	}
	return result, nil
}

// ExportAllSessionSummaries follows every page inside one read transaction so
// a combined JSON or NDJSON artifact has one pricing and identity snapshot.
func (store *Export) ExportAllSessionSummaries(
	ctx context.Context, opts SessionExportOptions,
) ([]SessionExportResult, error) {
	return store.exportAllSessionSummaries(ctx, opts, nil, nil)
}

func (store *Export) exportAllSessionSummaries(
	ctx context.Context,
	opts SessionExportOptions,
	afterPage func(int, *sql.Tx) error,
	observe func(string, []any),
) ([]SessionExportResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if afterPage == nil && observe == nil &&
		opts.SchemaVersion != export.SessionSummaryIDOrderSchemaVersion {
		return store.exportAllSessionSummariesBulk(ctx, opts)
	}
	normalized, _, _, _, err := store.normalizeSessionExportRequest(opts, true)
	if err != nil {
		return nil, err
	}
	tx, pin, err := store.beginSessionExportSnapshot(ctx, opts.wants("model_usage"))
	if err != nil {
		return nil, fmt.Errorf("starting complete session export snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	txCache := &sessionExportTxCache{allPages: true, usageCachePin: pin}
	defer txCache.close()
	if err := store.sessionExportFolderMachines(ctx, tx, txCache, &normalized.Filter); err != nil {
		return nil, err
	}
	where, args := buildSessionExportFilterForAlias(normalized.Filter, "sessions")
	if err := store.materializeSessionExportActivitySort(
		ctx, tx, where, args,
	); err != nil {
		return nil, err
	}
	pages := []SessionExportResult{}
	for {
		result, err := store.exportSessionSummariesTx(
			ctx, tx, opts, false,
			sessionExportActivitySource{
				materialized: true, where: where, args: args, observe: observe,
				cache: txCache,
			},
		)
		if err != nil {
			return nil, err
		}
		pages = append(pages, result)
		if afterPage != nil {
			if err := afterPage(len(pages), tx); err != nil {
				return nil, err
			}
		}
		if result.NextCursor == "" {
			break
		}
		opts.Cursor = result.NextCursor
	}
	if err := store.dropSessionExportActivitySort(ctx, tx); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("committing complete session export snapshot: %w", err)
	}
	return pages, nil
}

func (store *Export) normalizeSessionExportRequest(
	opts SessionExportOptions, allowIDOrder bool,
) (SessionExportOptions, string, sessionExportCursorPayload, sessionExportCursorFilters, error) {
	if opts.Limit <= 0 || opts.Limit > db.MaxSessionLimit {
		opts.Limit = db.MaxSessionLimit
	}
	if opts.Format == "" {
		opts.Format = "json"
	}
	if opts.SchemaVersion == 0 {
		opts.SchemaVersion = export.SessionSummarySchemaVersion
	}
	order := sessionExportOrder
	switch opts.SchemaVersion {
	case export.SessionSummarySchemaVersion:
	case export.SessionSummaryIDOrderSchemaVersion:
		if !allowIDOrder {
			return opts, "", sessionExportCursorPayload{}, sessionExportCursorFilters{},
				fmt.Errorf("unsupported session export schema version: %d", opts.SchemaVersion)
		}
		order = sessionExportIDOrder
	default:
		return opts, "", sessionExportCursorPayload{}, sessionExportCursorFilters{},
			fmt.Errorf("unsupported session export schema version: %d", opts.SchemaVersion)
	}
	for _, folder := range opts.Filter.StartFolders {
		if !utf8.ValidString(folder) {
			return opts, "", sessionExportCursorPayload{}, sessionExportCursorFilters{}, errors.New("start-folder filter must be valid UTF-8")
		}
	}
	opts.Filter = canonicalSessionExportFilter(opts.Filter)
	filters := sessionExportFilters(opts.Filter)
	if opts.Fields != nil {
		opts.StartFolders = slices.Contains(opts.Fields, "start_folder")
		opts.Locality = slices.Contains(opts.Fields, "locality")
	}

	var cursor sessionExportCursorPayload
	if opts.Cursor != "" {
		var err error
		cursor, err = store.decodeSessionExportCursor(opts.Cursor)
		if err != nil {
			return opts, "", cursor, filters, err
		}
		switch cursor.Order {
		case sessionExportOrder:
			opts.SchemaVersion = export.SessionSummarySchemaVersion
		case sessionExportIDOrder:
			if !allowIDOrder {
				return opts, "", cursor, filters, fmt.Errorf("%w: order changed", ErrSessionExportCursorConflict)
			}
			opts.SchemaVersion = export.SessionSummaryIDOrderSchemaVersion
		default:
			return opts, "", cursor, filters, fmt.Errorf("%w: order changed", ErrSessionExportCursorConflict)
		}
		order = cursor.Order
		if opts.UseCursorFilter {
			opts.Filter = sessionExportFilterFromCursor(cursor.Filters)
			filters = cursor.Filters
		} else {
			equal, err := sessionExportFiltersEqual(cursor.Filters, filters)
			if err != nil {
				return opts, "", cursor, filters, err
			}
			if !equal {
				return opts, "", cursor, filters, fmt.Errorf("%w: filters changed", ErrSessionExportCursorConflict)
			}
		}
	}
	return opts, order, cursor, filters, nil
}

func ensureSessionExportTxIdentity(
	ctx context.Context, tx *sql.Tx, txCache *sessionExportTxCache,
) (projectdb.ExportArchiveIdentity, error) {
	if txCache != nil && txCache.identityLoaded {
		return txCache.identity, nil
	}
	id, err := projectdb.LoadExportArchiveIdentity(ctx, tx)
	if err != nil {
		return projectdb.ExportArchiveIdentity{}, err
	}
	if txCache != nil {
		txCache.identity = id
		txCache.identityLoaded = true
	}
	return id, nil
}

func ensureSessionExportTxMachineIdentities(ctx context.Context, tx *sql.Tx, cache *sessionExportTxCache) (db.MachineIdentities, error) {
	if cache != nil && cache.idsLoaded {
		return cache.ids, nil
	}
	ids, err := db.LoadMachineIdentities(ctx, tx)
	if err != nil {
		return ids, err
	}
	if cache != nil {
		cache.ids = ids
		cache.idsLoaded = true
	}
	return ids, nil
}

func (store *Export) sessionExportFolderMachines(ctx context.Context, tx *sql.Tx, cache *sessionExportTxCache, filter *db.SessionFilter) error {
	if len(filter.StartFolders) == 0 {
		return nil
	}
	ids, err := ensureSessionExportTxMachineIdentities(ctx, tx, cache)
	if err != nil {
		return err
	}
	if ids.Local == "" {
		// A matching legacy 'local' session has no known origin.
		legacyFilter := *filter
		legacyFilter.StartFolderMachines = []string{"local"}
		where, args := buildSessionExportFilterForAlias(legacyFilter, "sessions")
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE `+where+`)`, args...).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return errors.New("start-folder filtering requires the archive local installation identity; run agentsview source sync first")
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT machine FROM sessions`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var machine string
		if err := rows.Scan(&machine); err != nil {
			return err
		}
		if strings.EqualFold(ids.Origin(machine, ""), store.ReportingMachine) {
			filter.StartFolderMachines = append(filter.StartFolderMachines, machine)
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}

func (store *Export) attachSessionExportMachineFields(
	ctx context.Context,
	tx *sql.Tx,
	rows []SessionSummaryRow,
	archiveID string,
	opts SessionExportOptions,
	txCache *sessionExportTxCache,
) error {
	var ids db.MachineIdentities
	if opts.StartFolders || opts.Locality || opts.wantsProjectRoot() {
		var err error
		ids, err = ensureSessionExportTxMachineIdentities(ctx, tx, txCache)
		if err != nil {
			return err
		}
	}
	local := store.ReportingMachine
	for i := range rows {
		row := &rows[i]
		if opts.Locality {
			row.Locality = ids.Locality(row.Agent, row.Machine, archiveID, local)
		}
		if !opts.StartFolders || local == "" || !strings.EqualFold(ids.Origin(row.Machine, archiveID), local) {
			row.StartFolder = ""
		}
		if local == "" || parser.IsAccountHostedAgent(parser.AgentType(row.Agent)) || !strings.EqualFold(ids.Origin(row.Machine, archiveID), local) {
			row.ProjectRoot = ""
		}
	}
	return nil
}

func setSessionProjectRoot(row *SessionSummaryRow, obs export.ProjectIdentityObservation) {
	if row.ProjectReference.Identity == nil || row.ProjectReference.Identity.Kind != export.ProjectKindMachineRoot {
		return
	}
	row.ProjectRoot = export.ProjectRepositoryPath(obs.RootPath, obs.WorktreeRootPath, obs.RepositoryPath)
}

func addSessionExportProjectEntry(
	projects map[string]export.ProjectMapEntry,
	ref export.ProjectReference,
) {
	next := export.ProjectMapEntry{
		DisplayLabel: ref.DisplayLabel,
		ProjectKey:   ref.ProjectKey,
		Resolution:   ref.Resolution,
		Identity:     export.ProjectCatalogIdentity(ref.Identity),
	}
	if existing, ok := projects[ref.ProjectKey]; ok {
		projects[ref.ProjectKey] = MergeSessionProjectCatalogEntry(existing, next)
	} else {
		projects[ref.ProjectKey] = next
	}
}

// exportAllSessionSummariesBulk serves ExportAllSessionSummaries in one pass
// without materializing a temporary sort table or looping 500-row SQL queries.
// When a snapshot-consistent usage-cache-v24 exists and the filter is broad,
// it preloads the separate usage-cache database concurrently alongside the
// archive reads on sessions.db.
func (store *Export) exportAllSessionSummariesBulk(
	ctx context.Context, opts SessionExportOptions,
) ([]SessionExportResult, error) {
	opts, _, cursor, filters, err := store.normalizeSessionExportRequest(opts, false)
	if err != nil {
		return nil, err
	}

	wantUsage := opts.wants("model_usage")
	tx, pin, err := store.beginSessionExportSnapshot(ctx, wantUsage)
	if err != nil {
		return nil, fmt.Errorf("starting complete session export snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	txCache := &sessionExportTxCache{usageCachePin: pin, allPages: true}
	defer txCache.close()

	identity, err := projectdb.LoadExportArchiveIdentity(ctx, tx)
	if err != nil {
		return nil, err
	}
	databaseID := identity.DatabaseID
	archiveID := identity.Scope.ArchiveID
	archiveScope := identity.Scope
	if opts.Cursor != "" && cursor.DatabaseID != databaseID {
		return nil, fmt.Errorf(
			"%w: cursor database %q does not match %q",
			ErrSessionExportCursorReset, cursor.DatabaseID, databaseID,
		)
	}

	txCache.identity = identity
	txCache.identityLoaded = true
	txCache.usageCacheTried = true
	txCache.projectRefMemo = make(map[export.ProjectIdentityObservation]export.ProjectReference, 64)
	if wantUsage {
		pricingRows, pricingDigest, err := store.LoadExportPricingSnapshot(ctx, tx, databaseID)
		if err != nil {
			return nil, err
		}
		txCache.pricingRows = pricingRows
		txCache.pricingDigest = pricingDigest
		txCache.pricingLoaded = true
		txCache.usageCachePin = nil
		txCache.usageCache = store.openSessionExportUsageCache(
			ctx, tx, pin, databaseID, pricingRows, pricingDigest,
		)
	}

	// Start bulk preloading the separate usage-cache database concurrently
	// with archive queries whenever the filter can match a large slice. Root
	// and child sessions both count: a 30-day window that includes one-shot
	// and automated sessions matches tens of thousands of root sessions.
	var bulkDone chan struct{}
	var bulkData *sessionExportBulkUsageCache
	var bulkErr error
	cancelBulk := context.CancelFunc(func() {})
	allowBulk := !hasNarrowSessionExportIndex(opts.Filter)
	hasTimeFilter := opts.Filter.Date != "" || opts.Filter.DateFrom != "" ||
		opts.Filter.DateTo != "" || opts.Filter.ActiveSince != ""
	speculateBulk := txCache.usageCache != nil &&
		allowBulk &&
		len(opts.Filter.StartFolders) == 0 &&
		opts.Filter.Date == "" &&
		(!hasTimeFilter || (!opts.Filter.ExcludeOneShot && opts.Filter.AutomatedScope == "all"))
	if speculateBulk {
		uc := txCache.usageCache
		var bulkCtx context.Context
		bulkCtx, cancelBulk = context.WithCancel(ctx)
		done := make(chan struct{})
		bulkDone = done
		go func() {
			defer close(done)
			bulkData, bulkErr = uc.loadBulkUsageCache(bulkCtx)
		}()
		// Ensure goroutine finishes before defer txCache.close() runs.
		defer func() {
			cancelBulk()
			<-done
		}()
	}

	if err := store.sessionExportFolderMachines(ctx, tx, txCache, &opts.Filter); err != nil {
		return nil, err
	}
	where, args := buildSessionExportFilterForAlias(opts.Filter, "sessions")
	initCap := 4096
	if len(opts.Filter.StartFolders) > 0 {
		initCap = 64
	} else if !hasTimeFilter && allowBulk {
		initCap = 65536
	} else if speculateBulk {
		initCap = 32768
	}
	rows, projects, err := store.querySessionExportAllRows(
		ctx, tx, where, args, cursor, archiveScope, txCache.projectRefMemo,
		opts, initCap,
	)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("committing complete session export snapshot: %w", err)
		}
		return []SessionExportResult{{
			SchemaVersion: opts.SchemaVersion,
			ArchiveID:     archiveID,
			DatabaseID:    databaseID,
			Rows:          []SessionSummaryRow{},
			Projects:      map[string]export.ProjectMapEntry{},
		}}, nil
	}

	if bulkDone != nil && hasTimeFilter && len(rows) <= sessionExportBulkUsageMinRows &&
		len(rows)*sessionExportChunkedUsageCost < txCache.usageCache.zoneSessions {
		// The window matched a small share of the cached sessions: loading
		// their rollups in chunks beats waiting for the whole zone. An
		// interrupted cache query only fails its own statement, so the
		// pinned cache snapshot stays usable.
		cancelBulk()
		<-bulkDone
		bulkDone, bulkData = nil, nil
	}
	if err := store.attachSessionExportMachineFields(ctx, tx, rows, archiveID, opts, txCache); err != nil {
		return nil, err
	}

	if opts.Fields == nil {
		if err := store.attachSessionExportWorktreesWithCache(ctx, tx, rows, txCache); err != nil {
			return nil, err
		}
		txCache.worktrees = nil
	}

	if bulkDone != nil {
		<-bulkDone
		if bulkErr != nil {
			if ctx.Err() != nil {
				return nil, bulkErr
			}
			// Degrade cleanly to the pinned archive transaction if preloading
			// the separate usage cache fails after open.
			txCache.close()
		} else {
			txCache.bulkUsageCache = bulkData
			bulkData = nil
		}
	} else if allowBulk && txCache.usageCache != nil && len(rows) > sessionExportBulkUsageMinRows {
		bulk, err := txCache.usageCache.loadBulkUsageCache(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			txCache.close()
		} else {
			txCache.bulkUsageCache = bulk
		}
	}

	var pricing *export.PricingBlock
	if wantUsage {
		if pricing, err = store.attachSessionExportUsageWithCache(ctx, tx, rows, txCache); err != nil {
			return nil, err
		}
	}
	txCache.bulkUsageCache = nil
	txCache.rateMemo = nil
	txCache.pricingRows = nil
	txCache.projectRefMemo = nil
	if opts.wantsPlanUsage() {
		if err := attachSessionExportPlanUsageBulk(ctx, tx, rows, allowBulk); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("committing complete session export snapshot: %w", err)
	}

	watermark := cursor.Watermark
	watermarkSort := cursor.WatermarkSort
	if watermark == "" {
		watermark = rows[0].LastActivityAt
		watermarkSort = rows[0].lastActivitySort
	}
	pageCount := (len(rows) + opts.Limit - 1) / opts.Limit
	pages := make([]SessionExportResult, 0, pageCount)
	for start := 0; start < len(rows); start += opts.Limit {
		end := min(start+opts.Limit, len(rows))
		pageRows := rows[start:end]
		next := ""
		if end < len(rows) {
			last := pageRows[len(pageRows)-1]
			next, err = store.encodeSessionExportCursor(sessionExportCursorPayload{
				DatabaseID:       databaseID,
				Filters:          filters,
				Order:            sessionExportOrder,
				Watermark:        watermark,
				WatermarkSort:    watermarkSort,
				LastActivityAt:   last.LastActivityAt,
				LastActivitySort: last.lastActivitySort,
				LastID:           last.ID,
				Limit:            opts.Limit,
			})
			if err != nil {
				return nil, err
			}
		}
		pagePricing := pricing
		pageProjects := projects
		if start > 0 {
			if projects != nil {
				pageProjects = map[string]export.ProjectMapEntry{}
			}
			if pricing != nil {
				clone := *pricing
				clone.Models = map[string]export.ModelPricingProvenance{}
				pagePricing = &clone
			}
		}
		pages = append(pages, SessionExportResult{
			SchemaVersion: opts.SchemaVersion,
			ArchiveID:     archiveID,
			DatabaseID:    databaseID,
			Rows:          pageRows,
			NextCursor:    next,
			Pricing:       pagePricing,
			Projects:      pageProjects,
		})
	}
	return pages, nil
}

func sessionExportBaseColumnsSQL(idExpr, startCwdExpr, activityCols string) string {
	return idExpr + `,
	sessions.transcript_revision,
	COALESCE(sessions.sync_marker, ''),
	sessions.local_modified_at,
	sessions.project,
	sessions.machine,
	sessions.agent,
	sessions.cwd,
	` + startCwdExpr + `,
	sessions.git_branch,
	sessions.started_at,
	sessions.ended_at,` + activityCols + `
	sessions.message_count,
	sessions.user_message_count,
	sessions.is_automated AS is_automated,
	sessions.parent_session_id,
	sessions.relationship_type,
	sessions.total_output_tokens,
	sessions.peak_context_tokens,
	sessions.has_total_output_tokens,
	sessions.has_peak_context_tokens`
}

func (store *Export) querySessionExportAllRows(
	ctx context.Context,
	q db.SessionExportQuerier,
	where string,
	args []any,
	cursor sessionExportCursorPayload,
	archiveScope export.IdentityScope,
	projectRefMemo map[export.ProjectIdentityObservation]export.ProjectReference,
	opts SessionExportOptions,
	initCap int,
) ([]SessionSummaryRow, map[string]export.ProjectMapEntry, error) {
	// The driver crosses into C once per column per row, so a field list
	// selects only the columns its fields and their loaders read. Usage reads
	// agent, start time, sync marker, and transcript revision; plan usage
	// reads agent; start folders, locality, and project fallback read machine.
	wants := func(fields ...string) bool {
		return slices.ContainsFunc(fields, opts.wants)
	}
	wantUsage, wantPlan, wantProject := opts.wants("model_usage"), opts.wantsPlanUsage(), opts.wants("project") || opts.wantsProjectRoot()
	var (
		row                                 SessionSummaryRow
		startedAt, endedAt, localModifiedAt sql.NullString
		parentID, relationship              sql.NullString
		automated, hasSnapshot, pathExact   bool
		activitySort                        sql.NullFloat64
		obs                                 export.ProjectIdentityObservation
		exprs                               []string
		dests                               []any
	)
	col := func(want bool, expr string, dest any) {
		if want {
			exprs = append(exprs, expr)
			dests = append(dests, dest)
		}
	}
	col(true, "sessions.id", &row.ID)
	col(wantUsage || wants("transcript_revision"), "sessions.transcript_revision", &row.TranscriptRevision)
	col(wantUsage, "COALESCE(sessions.sync_marker, '')", &row.syncMarker)
	col(wants("local_modified_at"), "sessions.local_modified_at", &localModifiedAt)
	col(wantProject, "sessions.project", &row.Project)
	col(wantProject || opts.StartFolders || opts.Locality, "sessions.machine", &row.Machine)
	col(wantUsage || wantPlan || opts.Locality || opts.wantsProjectRoot() || wants("agent"), "sessions.agent", &row.Agent)
	col(opts.Fields == nil, "sessions.cwd", &row.Cwd)
	col(opts.StartFolders, "sessions.start_cwd", &row.StartFolder)
	col(opts.Fields == nil, "sessions.git_branch", &row.GitBranch)
	col(wantUsage || wants("started_at", "duration_seconds"), "sessions.started_at", &startedAt)
	col(wants("ended_at", "duration_seconds"), "sessions.ended_at", &endedAt)
	col(true, usagedb.SessionExportLastActivityExprFor("sessions"), &row.LastActivityAt)
	col(true, sessionExportLastActivitySortExprFor("sessions"), &activitySort)
	col(wants("message_count"), "sessions.message_count", &row.MessageCount)
	col(wants("user_message_count", "turn_count"), "sessions.user_message_count", &row.UserMessageCount)
	col(wants("classification", "is_automated"), "sessions.is_automated", &automated)
	col(wants("parent_session_id"), "sessions.parent_session_id", &parentID)
	col(wants("relationship_type"), "sessions.relationship_type", &relationship)
	col(wants("total_output_tokens"), "sessions.total_output_tokens", &row.TotalOutputTokens)
	col(wants("peak_context_tokens"), "sessions.peak_context_tokens", &row.PeakContextTokens)
	col(wants("has_total_output_tokens"), "sessions.has_total_output_tokens", &row.HasTotalOutputTokens)
	col(wants("has_peak_context_tokens"), "sessions.has_peak_context_tokens", &row.HasPeakContextTokens)
	// Counting each matched session's assistant messages through the
	// idx_messages_session_role seek avoids scanning every archived
	// assistant message when a time window matches a fraction of sessions.
	col(wants("assistant_message_count"), `(SELECT COUNT(*) FROM messages m
	 WHERE m.session_id = sessions.id AND m.role = 'assistant' AND m.is_system = 0)`, &row.AssistantMessageCount)
	for _, c := range []struct {
		expr string
		dest any
	}{
		{"p.session_id IS NOT NULL", &hasSnapshot},
		{"COALESCE(p.project, '')", &obs.Project},
		{"COALESCE(p.machine, '')", &obs.Machine},
		{"COALESCE(p.root_path, '')", &obs.RootPath},
		{"COALESCE(p.git_remote, '')", &obs.GitRemote},
		{"COALESCE(p.git_remote_name, '')", &obs.GitRemoteName},
		{"COALESCE(p.repository_path, '')", &obs.RepositoryPath},
		{"COALESCE(p.worktree_name, '')", &obs.WorktreeName},
		{"COALESCE(p.worktree_root_path, '')", &obs.WorktreeRootPath},
		{"COALESCE(p.worktree_relationship, '')", &obs.WorktreeRelationship},
		{"COALESCE(p.checkout_state, '')", &obs.CheckoutState},
		{"COALESCE(p.git_branch, '')", &obs.GitBranch},
		{"COALESCE(p.remote_resolution, '')", &obs.RemoteResolution},
		{"COALESCE(p.path_exact, 0)", &pathExact},
	} {
		col(wantProject, c.expr, c.dest)
	}
	query := "SELECT\n\t" + strings.Join(exprs, ",\n\t") + "\nFROM sessions\n"
	if wantProject {
		query += "LEFT JOIN session_project_identity_snapshots p ON p.session_id = sessions.id\n"
	}
	query += "WHERE " + where
	sqlRows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("querying all session summary export rows: %w", err)
	}
	defer sqlRows.Close()

	hasCursorBound := cursor.LastActivityAt != "" || cursor.LastID != ""
	out := make([]SessionSummaryRow, 0, initCap)
	for sqlRows.Next() {
		row = SessionSummaryRow{}
		obs = export.ProjectIdentityObservation{}
		if err := sqlRows.Scan(dests...); err != nil {
			return nil, nil, fmt.Errorf("scanning all session summary export rows: %w", err)
		}
		if !activitySort.Valid {
			continue
		}
		row.lastActivitySort = activitySort.Float64
		if cursor.WatermarkSort != 0 && row.lastActivitySort > cursor.WatermarkSort {
			continue
		}
		if hasCursorBound && (row.lastActivitySort > cursor.LastActivitySort ||
			(row.lastActivitySort == cursor.LastActivitySort && row.ID <= cursor.LastID)) {
			continue
		}
		finishSessionSummaryRow(&row, startedAt, localModifiedAt, endedAt, parentID, relationship, automated)
		if wantProject {
			if !hasSnapshot {
				obs = export.ProjectIdentityObservation{
					Project: row.Project,
					Machine: row.Machine,
				}
			} else {
				obs.SessionID = row.ID
			}
			if !pathExact {
				obs.RootPath, obs.RepositoryPath, obs.WorktreeRootPath = "", "", ""
			}
			row.ProjectReference = projectdb.ResolveExportProjectRef(obs, archiveScope, projectRefMemo)
			if opts.wantsProjectRoot() {
				setSessionProjectRoot(&row, obs)
			}
		}
		out = append(out, row)
	}
	if err := sqlRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterating all session summary export rows: %w", err)
	}
	slices.SortFunc(out, func(a, b SessionSummaryRow) int {
		if d := cmp.Compare(b.lastActivitySort, a.lastActivitySort); d != 0 {
			return d
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if !opts.wants("project") {
		return out, nil, nil
	}
	projects := make(map[string]export.ProjectMapEntry, 64)
	for i := range out {
		addSessionExportProjectEntry(projects, out[i].ProjectReference)
	}
	return out, projects, nil
}

func attachSessionExportPlanUsageBulk(
	ctx context.Context,
	q db.SessionExportQuerier,
	rows []SessionSummaryRow,
	allowBulk bool,
) error {
	if len(rows) == 0 {
		return nil
	}
	if !allowBulk || len(rows) <= 2000 {
		for start := 0; start < len(rows); start += db.MaxSQLVars {
			end := min(start+db.MaxSQLVars, len(rows))
			if err := attachSessionExportPlanUsage(ctx, q, rows[start:end]); err != nil {
				return err
			}
		}
		return nil
	}
	return attachSessionExportPlanUsageQuery(
		ctx, q, rows,
		`SELECT session_id, `+db.SessionPlanUsageColumns+` FROM session_plan_usage`,
		nil, 256,
	)
}

func (store *Export) exportSessionSummariesTx(
	ctx context.Context, tx *sql.Tx, opts SessionExportOptions,
	cursorIntegrity bool, activitySource sessionExportActivitySource,
) (SessionExportResult, error) {
	opts, order, cursor, filters, err := store.normalizeSessionExportRequest(opts, true)
	if err != nil {
		return SessionExportResult{}, err
	}

	txCache := activitySource.cache
	if txCache == nil {
		txCache = &sessionExportTxCache{}
		defer txCache.close()
	}
	// Reuse the materialization filter so time-based termination cutoffs
	// cannot change between pages of the same export snapshot.
	where, args := activitySource.where, activitySource.args
	if !activitySource.materialized {
		if err := store.sessionExportFolderMachines(ctx, tx, txCache, &opts.Filter); err != nil {
			return SessionExportResult{}, err
		}
		if order == sessionExportIDOrder && cursor.LastID != "" &&
			!hasNarrowSessionExportIndex(opts.Filter) {
			where, args = buildSessionExportIDOrderFilterForAlias(
				opts.Filter, activitySource.sessionAlias(),
			)
		} else {
			where, args = buildSessionExportFilterForAlias(
				opts.Filter, activitySource.sessionAlias(),
			)
		}
	}
	identity, err := ensureSessionExportTxIdentity(ctx, tx, txCache)
	if err != nil {
		return SessionExportResult{}, err
	}
	databaseID := identity.DatabaseID
	archiveID := identity.Scope.ArchiveID
	archiveScope := identity.Scope
	if opts.Cursor != "" && cursor.DatabaseID != databaseID {
		return SessionExportResult{}, fmt.Errorf(
			"%w: cursor database %q does not match %q",
			ErrSessionExportCursorReset, cursor.DatabaseID, databaseID,
		)
	}
	emptyResult := func() SessionExportResult {
		return SessionExportResult{
			SchemaVersion: opts.SchemaVersion,
			ArchiveID:     archiveID,
			DatabaseID:    databaseID,
			Rows:          []SessionSummaryRow{},
			Projects:      map[string]export.ProjectMapEntry{},
		}
	}

	watermark := cursor.Watermark
	watermarkSort := cursor.WatermarkSort
	needSnapshot := cursorIntegrity && (cursor.SnapshotDigest != "" || cursor.SnapshotCount != 0)
	needPrefix := cursorIntegrity && (cursor.PrefixDigest != "" || cursor.PrefixCount != 0)

	var resultRows []SessionSummaryRow
	var next string

	// V7 paginated calls with cursor integrity scan the filtered snapshot once
	// to compute watermark, snapshot/prefix fingerprints, and the exact page IDs,
	// then hydrate only the <= limit emitted rows by primary key.
	useSinglePassV7 := cursorIntegrity && order == sessionExportOrder &&
		!activitySource.materialized && (opts.Cursor == "" || needSnapshot)
	if useSinglePassV7 {
		scan, err := store.sessionExportSinglePassV7(
			ctx, tx, where, args, opts.Cursor == "", watermarkSort,
			needPrefix, cursor.LastActivitySort, cursor.LastID,
			opts.Limit, activitySource.observe,
		)
		if err != nil {
			return SessionExportResult{}, err
		}
		if opts.Cursor == "" {
			if scan.snapCount == 0 {
				return emptyResult(), nil
			}
			watermark = scan.watermark
			watermarkSort = scan.watermarkSort
		} else {
			if scan.snapCount != cursor.SnapshotCount || scan.snapDigest != cursor.SnapshotDigest {
				return SessionExportResult{}, fmt.Errorf(
					"%w: session export snapshot changed",
					ErrSessionExportCursorReset,
				)
			}
			if needPrefix && (scan.prefCount != cursor.PrefixCount || scan.prefDigest != cursor.PrefixDigest) {
				return SessionExportResult{}, fmt.Errorf(
					"%w: session export snapshot changed",
					ErrSessionExportCursorReset,
				)
			}
		}
		resultRows, err = store.hydrateSessionExportRowsByID(ctx, tx, scan.pageEntries)
		if err != nil {
			return SessionExportResult{}, err
		}
		if scan.hasMore && len(resultRows) > 0 {
			last := resultRows[len(resultRows)-1]
			var prefixCount int
			var prefixDigest string
			switch {
			case last.lastActivitySort == 0 || last.ID == "":
				prefixCount, prefixDigest = 0, ""
			case opts.Cursor == "":
				prefixCount = scan.prefCount
				prefixDigest = scan.prefDigest
			case scan.prefHash != nil:
				prefixCount, prefixDigest = extendSessionExportPrefixFingerprint(
					scan.prefHash, scan.prefCount, resultRows)
			default:
				prefixCount, prefixDigest, _, err = store.sessionExportPrefixFingerprintWithHash(
					ctx, tx, where, args, watermarkSort, last.lastActivitySort, last.ID, activitySource.observe)
				if err != nil {
					return SessionExportResult{}, err
				}
			}
			next, err = store.encodeSessionExportCursor(sessionExportCursorPayload{
				SchemaVersion:    0,
				DatabaseID:       databaseID,
				Filters:          filters,
				Order:            order,
				Watermark:        watermark,
				WatermarkSort:    watermarkSort,
				LastActivityAt:   last.LastActivityAt,
				LastActivitySort: last.lastActivitySort,
				LastID:           last.ID,
				Limit:            opts.Limit,
				SnapshotCount:    scan.snapCount,
				SnapshotDigest:   scan.snapDigest,
				PrefixCount:      prefixCount,
				PrefixDigest:     prefixDigest,
			})
			if err != nil {
				return SessionExportResult{}, err
			}
		}
	} else {
		if watermark == "" {
			watermark, watermarkSort, err = store.sessionExportWatermarkFrom(ctx, tx, where, args, activitySource, order)
			if err != nil {
				return SessionExportResult{}, err
			}
		}
		if watermark == "" {
			return emptyResult(), nil
		}
		var verifiedPrefixCount int
		var verifiedPrefixHash hash.Hash
		if needPrefix {
			count, digest, prefHash, err := store.sessionExportPrefixFingerprintWithHash(
				ctx, tx, where, args, watermarkSort,
				cursor.LastActivitySort, cursor.LastID, activitySource.observe)
			if err != nil {
				return SessionExportResult{}, err
			}
			if count != cursor.PrefixCount || digest != cursor.PrefixDigest {
				return SessionExportResult{}, fmt.Errorf(
					"%w: session export snapshot changed",
					ErrSessionExportCursorReset,
				)
			}
			verifiedPrefixCount = count
			verifiedPrefixHash = prefHash
		}

		if order == sessionExportIDOrder {
			cursor.Order, cursor.Watermark = order, watermark
		}
		rows, err := store.querySessionExportRowsFrom(
			ctx, tx, where, args, watermarkSort, cursor, opts.Limit,
			activitySource,
		)
		if err != nil {
			return SessionExportResult{}, err
		}

		resultRows = rows
		if len(resultRows) > opts.Limit {
			resultRows = resultRows[:opts.Limit]
			last := resultRows[len(resultRows)-1]
			var snapshotCount, prefixCount int
			var snapshotDigest, prefixDigest string
			if cursorIntegrity && order == sessionExportOrder {
				snapshotCount, snapshotDigest, err = store.sessionExportSnapshotFingerprint(
					ctx, tx, where, args, watermarkSort, activitySource.observe)
				if err != nil {
					return SessionExportResult{}, err
				}
				switch {
				case last.lastActivitySort == 0 || last.ID == "":
					prefixCount, prefixDigest = 0, ""
				case verifiedPrefixHash != nil:
					prefixCount, prefixDigest = extendSessionExportPrefixFingerprint(
						verifiedPrefixHash, verifiedPrefixCount, resultRows)
				default:
					prefixCount, prefixDigest, _, err = store.sessionExportPrefixFingerprintWithHash(
						ctx, tx, where, args, watermarkSort, last.lastActivitySort, last.ID, activitySource.observe)
					if err != nil {
						return SessionExportResult{}, err
					}
				}
			}
			cursorVersion := 0
			if order == sessionExportIDOrder {
				cursorVersion = opts.SchemaVersion
			}
			next, err = store.encodeSessionExportCursor(sessionExportCursorPayload{
				SchemaVersion:    cursorVersion,
				DatabaseID:       databaseID,
				Filters:          filters,
				Order:            order,
				Watermark:        watermark,
				WatermarkSort:    watermarkSort,
				LastActivityAt:   last.LastActivityAt,
				LastActivitySort: last.lastActivitySort,
				LastID:           last.ID,
				Limit:            opts.Limit,
				SnapshotCount:    snapshotCount,
				SnapshotDigest:   snapshotDigest,
				PrefixCount:      prefixCount,
				PrefixDigest:     prefixDigest,
			})
			if err != nil {
				return SessionExportResult{}, err
			}
		}
	}
	if opts.wants("assistant_message_count") {
		if err := attachSessionExportAssistantCounts(ctx, tx, resultRows); err != nil {
			return SessionExportResult{}, err
		}
	}
	var pricing *export.PricingBlock
	if opts.wants("model_usage") {
		if pricing, err = store.attachSessionExportUsageWithCache(ctx, tx, resultRows, txCache); err != nil {
			return SessionExportResult{}, err
		}
	}
	if opts.Fields == nil {
		if err := store.attachSessionExportWorktreesWithCache(ctx, tx, resultRows, txCache); err != nil {
			return SessionExportResult{}, err
		}
	}
	if opts.wantsPlanUsage() {
		if err := attachSessionExportPlanUsage(ctx, tx, resultRows); err != nil {
			return SessionExportResult{}, err
		}
	}
	var projects map[string]export.ProjectMapEntry
	if opts.wants("project") || opts.wantsProjectRoot() {
		if txCache.projectRefMemo == nil {
			txCache.projectRefMemo = make(map[export.ProjectIdentityObservation]export.ProjectReference, 64)
		}
		loaded, err := projectdb.LoadExportProjectReferencesWithDetails(
			ctx, tx, sessionExportIDs(resultRows), archiveScope, txCache.projectRefMemo, opts.wantsProjectRoot(),
		)
		if err != nil {
			return SessionExportResult{}, err
		}
		if opts.wants("project") {
			projects = make(map[string]export.ProjectMapEntry, len(resultRows))
		}
		for i := range resultRows {
			reference, ok := loaded.References[resultRows[i].ID]
			if !ok {
				reference = projectdb.ResolveExportProjectRef(export.ProjectIdentityObservation{
					Project: resultRows[i].Project,
					Machine: resultRows[i].Machine,
				}, archiveScope, txCache.projectRefMemo)
			}
			resultRows[i].ProjectReference = reference
			if obs, ok := loaded.Observations[resultRows[i].ID]; ok {
				setSessionProjectRoot(&resultRows[i], obs)
			}
			if projects != nil {
				addSessionExportProjectEntry(projects, reference)
			}
		}
	}
	if err := store.attachSessionExportMachineFields(ctx, tx, resultRows, archiveID, opts, txCache); err != nil {
		return SessionExportResult{}, err
	}
	return SessionExportResult{
		SchemaVersion: opts.SchemaVersion,
		ArchiveID:     archiveID,
		DatabaseID:    databaseID,
		Rows:          resultRows,
		NextCursor:    next,
		Pricing:       pricing,
		Projects:      projects,
	}, nil
}

func MergeSessionProjectCatalogEntry(
	existing, next export.ProjectMapEntry,
) export.ProjectMapEntry {
	if existing.Resolution == export.ProjectResolutionAmbiguous ||
		next.Resolution == export.ProjectResolutionAmbiguous ||
		(existing.Identity != nil && next.Identity != nil &&
			existing.Identity.Key != next.Identity.Key) {
		return export.ProjectMapEntry{
			DisplayLabel: existing.DisplayLabel,
			ProjectKey:   existing.ProjectKey,
			Resolution:   export.ProjectResolutionAmbiguous,
		}
	}
	if existing.Identity == nil && next.Identity != nil {
		return next
	}
	return existing
}

func (s sessionExportActivitySource) sessionAlias() string {
	if s.materialized {
		return "sessions"
	}
	return ""
}

func sessionExportBaseDialect() db.QueryDialect {
	d := db.SQLiteQueryDialect()
	// Prevent idx_sessions_message_count (which matches ~99% of sessions) from
	// hijacking broad scans and causing random table lookups.
	d.NonEmptyPredicate = func(col string) string { return "+" + col + " > 0" }
	return d
}

func sessionExportSQLiteDialect() db.QueryDialect {
	d := sessionExportBaseDialect()
	// Let ActiveSince / DateFrom seek idx_sessions_search_recency for closed
	// sessions while falling back to the message-aware expression only for
	// rows with missing or unparseable ended_at (indexed by idx_sessions_ended
	// and idx_sessions_search_recency).
	baseDateEnd := d.DateEndExpr
	d.DateEndGTE = func(q func(string) string, b *db.QueryBuilder, ts string) string {
		ended := q("ended_at")
		started := q("started_at")
		recency := "julianday(COALESCE(" + ended + ", " + started + "))"
		p1 := "julianday(" + b.Add(ts) + ")"
		p2 := "julianday(" + b.Add(ts) + ")"
		p3 := "julianday(" + b.Add(ts) + ")"
		p4 := "julianday(" + b.Add(ts) + ")"
		fallback := baseDateEnd(q)
		return "((" + ended + " IS NOT NULL AND " + ended + " != '' AND " +
			recency + " >= " + p1 + ")" +
			" OR (" + ended + " IS NULL AND " + fallback + " >= " + p2 + ")" +
			" OR (" + ended + " = '' AND " + fallback + " >= " + p3 + ")" +
			" OR (" + recency + " IS NULL AND " + fallback + " >= " + p4 + "))"
	}
	return d
}

func buildSessionExportFilterForAlias(
	f db.SessionFilter, qualifier string,
) (string, []any) {
	b := db.NewQueryBuilder(sessionExportSQLiteDialect(), 0)
	where := db.BuildSessionFilterWithBuilder(f, b, qualifier)
	return where, b.Args()
}

func hasNarrowSessionExportIndex(f db.SessionFilter) bool {
	return f.Project != "" || f.Machine != "" || f.Agent != "" ||
		f.GitBranch != "" || f.HasSecret || f.Starred
}

// buildSessionExportIDOrderFilterForAlias omits the multi-index OR recency
// rewrite so paginated ID-order scans walk sessions' primary key (id > ?) in
// order without materializing a temp B-tree sort of every matching row.
func buildSessionExportIDOrderFilterForAlias(
	f db.SessionFilter, qualifier string,
) (string, []any) {
	b := db.NewQueryBuilder(sessionExportBaseDialect(), 0)
	where := db.BuildSessionFilterWithBuilder(f, b, qualifier)
	return where, b.Args()
}

func (store *Export) materializeSessionExportActivitySort(
	ctx context.Context, tx *sql.Tx, where string, args []any,
) error {
	if _, err := tx.ExecContext(ctx, `
		CREATE TEMP TABLE `+sessionExportActivityTable+` (
			id TEXT PRIMARY KEY,
			last_activity_at TEXT,
			last_activity_sort REAL
		)`); err != nil {
		return fmt.Errorf("creating session export activity table: %w", err)
	}
	activityExpr := usagedb.SessionExportLastActivityExprFor("sessions")
	activitySortExpr := sessionExportLastActivitySortExprFor("sessions")
	_, err := tx.ExecContext(ctx, `
		INSERT INTO `+sessionExportActivityTable+` (
			id, last_activity_at, last_activity_sort
		)
		SELECT sessions.id, `+activityExpr+`, `+activitySortExpr+`
		FROM sessions
		WHERE `+where, args...)
	if err != nil {
		return fmt.Errorf("populating session export activity table: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`CREATE INDEX `+sessionExportActivityIndex+` ON `+
			sessionExportActivityTable+` (last_activity_sort DESC, id ASC)`,
	); err != nil {
		return fmt.Errorf("indexing session export activity table: %w", err)
	}
	return nil
}

func (store *Export) dropSessionExportActivitySort(
	ctx context.Context, tx *sql.Tx,
) error {
	if _, err := tx.ExecContext(ctx,
		`DROP TABLE IF EXISTS `+sessionExportActivityTable,
	); err != nil {
		return fmt.Errorf("dropping session export activity table: %w", err)
	}
	return nil
}

func sessionExportWatermarkQuery(
	source sessionExportActivitySource,
	where string,
	args []any,
	order string,
) (string, []any) {
	if order == sessionExportIDOrder {
		return `SELECT COALESCE(MAX(created_at), ''), 0 FROM sessions`, nil
	}
	if source.materialized {
		return `SELECT last_activity_at, last_activity_sort
		FROM ` + sessionExportActivityTable + ` INDEXED BY ` +
			sessionExportActivityIndex + `
		ORDER BY last_activity_sort DESC, id ASC
		LIMIT 1`, nil
	}
	activityExpr := sessionExportLastActivityExpr()
	activitySortExpr := sessionExportLastActivitySortExpr()
	return `SELECT ` + activityExpr + `, ` + activitySortExpr + `
		FROM sessions WHERE ` + where + `
		ORDER BY ` + activitySortExpr + ` DESC, id ASC
		LIMIT 1`, args
}

func (store *Export) sessionExportWatermarkFrom(
	ctx context.Context,
	q db.SessionExportQuerier,
	where string,
	args []any,
	source sessionExportActivitySource,
	order string,
) (string, float64, error) {
	query, queryArgs := sessionExportWatermarkQuery(source, where, args, order)
	if source.observe != nil {
		source.observe(query, append([]any(nil), queryArgs...))
	}
	var watermark string
	var watermarkSort sql.NullFloat64
	if err := q.QueryRowContext(
		ctx, query, queryArgs...,
	).Scan(&watermark, &watermarkSort); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, nil
		}
		return "", 0, fmt.Errorf("querying session export watermark: %w", err)
	}
	if !watermarkSort.Valid {
		return "", 0, nil
	}
	return watermark, watermarkSort.Float64, nil
}

func (store *Export) sessionExportPrefixFingerprint(
	ctx context.Context,
	q db.SessionExportQuerier,
	where string,
	args []any,
	watermarkSort float64,
	lastActivitySort float64,
	lastID string,
) (int, string, error) {
	count, digest, _, err := store.sessionExportPrefixFingerprintWithHash(
		ctx, q, where, args, watermarkSort, lastActivitySort, lastID, nil)
	return count, digest, err
}

func (store *Export) sessionExportPrefixFingerprintWithHash(
	ctx context.Context,
	q db.SessionExportQuerier,
	where string,
	args []any,
	watermarkSort float64,
	lastActivitySort float64,
	lastID string,
	observe func(string, []any),
) (int, string, hash.Hash, error) {
	if lastActivitySort == 0 || lastID == "" {
		return 0, "", nil, nil
	}
	activityExpr := sessionExportLastActivityExpr()
	activitySortExpr := sessionExportLastActivitySortExpr()
	queryArgs := append([]any{}, args...)
	queryArgs = append(queryArgs,
		watermarkSort, lastActivitySort, lastActivitySort, lastID)
	query := `
SELECT id,
       ` + activityExpr + ` AS last_activity_at,
       ` + activitySortExpr + ` AS last_activity_sort
FROM sessions
WHERE ` + where + `
  AND ` + activitySortExpr + ` <= ?
  AND (` + activitySortExpr + ` > ?
       OR (` + activitySortExpr + ` = ? AND id <= ?))
ORDER BY last_activity_sort DESC, id ASC`

	if observe != nil {
		observe(query, append([]any(nil), queryArgs...))
	}
	return sessionExportFingerprintRows(
		ctx, q, "session export cursor prefix", query, queryArgs)
}

func (store *Export) sessionExportSnapshotFingerprint(
	ctx context.Context,
	q db.SessionExportQuerier,
	where string,
	args []any,
	watermarkSort float64,
	observe func(string, []any),
) (int, string, error) {
	if watermarkSort == 0 {
		return 0, "", nil
	}
	activityExpr := sessionExportLastActivityExpr()
	activitySortExpr := sessionExportLastActivitySortExpr()
	queryArgs := append(append([]any{}, args...), watermarkSort)
	query := `
SELECT id,
       ` + activityExpr + ` AS last_activity_at,
       ` + activitySortExpr + ` AS last_activity_sort
FROM sessions
WHERE ` + where + `
  AND ` + activitySortExpr + ` <= ?
ORDER BY last_activity_sort DESC, id ASC`
	if observe != nil {
		observe(query, append([]any(nil), queryArgs...))
	}
	count, digest, _, err := sessionExportFingerprintRows(
		ctx, q, "session export cursor snapshot", query, queryArgs)
	return count, digest, err
}

type sessionExportV7ScanResult struct {
	watermark     string
	watermarkSort float64
	snapCount     int
	snapDigest    string
	prefCount     int
	prefDigest    string
	prefHash      hash.Hash
	pageEntries   []sessionExportOrderedEntry
	hasMore       bool
}

// sessionExportSinglePassV7 scans the filtered snapshot once in exact
// (last_activity_sort DESC, id ASC) order, computing watermark (on page 1),
// snapshot and prefix SHA-256 digests, and capturing the <= limit page entries
// so callers can hydrate only those rows by primary key instead of rescanning.
func (store *Export) sessionExportSinglePassV7(
	ctx context.Context,
	q db.SessionExportQuerier,
	where string,
	args []any,
	firstPage bool,
	watermarkSort float64,
	includePrefix bool,
	lastActivitySort float64,
	lastID string,
	limit int,
	observe func(string, []any),
) (sessionExportV7ScanResult, error) {
	if !firstPage && watermarkSort == 0 {
		return sessionExportV7ScanResult{}, nil
	}
	activityExpr := sessionExportLastActivityExpr()
	activitySortExpr := sessionExportLastActivitySortExpr()
	queryArgs := append([]any{}, args...)
	whereClause := where
	if !firstPage {
		whereClause += " AND " + activitySortExpr + " <= ?"
		queryArgs = append(queryArgs, watermarkSort)
	}
	query := `
SELECT id,
       ` + activityExpr + ` AS last_activity_at,
       ` + activitySortExpr + ` AS last_activity_sort
FROM sessions
WHERE ` + whereClause + `
ORDER BY last_activity_sort DESC, id ASC`
	if observe != nil {
		observe(query, append([]any(nil), queryArgs...))
	}
	rows, err := q.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return sessionExportV7ScanResult{}, fmt.Errorf("querying session export cursor snapshot: %w", err)
	}
	defer rows.Close()

	snapHash := sha256.New()
	var prefHash hash.Hash
	if firstPage || (includePrefix && lastActivitySort != 0 && lastID != "") {
		prefHash = sha256.New()
	}
	res := sessionExportV7ScanResult{
		pageEntries: make([]sessionExportOrderedEntry, 0, min(limit, 64)),
	}
	for rows.Next() {
		var id, activity string
		var activitySort sql.NullFloat64
		if err := rows.Scan(&id, &activity, &activitySort); err != nil {
			return sessionExportV7ScanResult{}, fmt.Errorf("scanning session export cursor snapshot: %w", err)
		}
		if !activitySort.Valid {
			continue
		}
		sortVal := activitySort.Float64
		if firstPage && res.snapCount == 0 {
			res.watermark = activity
			res.watermarkSort = sortVal
		}
		res.snapCount++
		writeSessionExportFingerprintRow(snapHash, sortVal, activity, id)
		if firstPage {
			if len(res.pageEntries) < limit {
				res.pageEntries = append(res.pageEntries, sessionExportOrderedEntry{
					id: id, lastActivityAt: activity, lastActivitySort: sortVal,
				})
				if prefHash != nil {
					res.prefCount++
					writeSessionExportFingerprintRow(prefHash, sortVal, activity, id)
				}
			} else {
				res.hasMore = true
			}
			continue
		}
		inPrefix := lastActivitySort != 0 && lastID != "" &&
			(sortVal > lastActivitySort || (sortVal == lastActivitySort && id <= lastID))
		if inPrefix {
			if prefHash != nil {
				res.prefCount++
				writeSessionExportFingerprintRow(prefHash, sortVal, activity, id)
			}
			continue
		}
		if len(res.pageEntries) < limit {
			res.pageEntries = append(res.pageEntries, sessionExportOrderedEntry{
				id: id, lastActivityAt: activity, lastActivitySort: sortVal,
			})
		} else {
			res.hasMore = true
		}
	}
	if err := rows.Err(); err != nil {
		return sessionExportV7ScanResult{}, fmt.Errorf("iterating session export cursor snapshot: %w", err)
	}
	res.snapDigest = hex.EncodeToString(snapHash.Sum(nil))
	if prefHash != nil {
		res.prefDigest = hex.EncodeToString(prefHash.Sum(nil))
		res.prefHash = prefHash
	}
	return res, nil
}

func (store *Export) hydrateSessionExportRowsByID(
	ctx context.Context,
	q db.SessionExportQuerier,
	entries []sessionExportOrderedEntry,
) ([]SessionSummaryRow, error) {
	if len(entries) == 0 {
		return []SessionSummaryRow{}, nil
	}
	indexByID := make(map[string]int, len(entries))
	ids := make([]string, len(entries))
	for i, e := range entries {
		indexByID[e.id] = i
		ids[i] = e.id
	}
	placeholders, args := db.InPlaceholders(ids)
	query := `
SELECT
	` + sessionExportBaseColumnsSQL("sessions.id", "sessions.start_cwd", "") + `
FROM sessions
WHERE sessions.id IN ` + placeholders
	sqlRows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("hydrating session summary export: %w", err)
	}
	defer sqlRows.Close()

	out := make([]SessionSummaryRow, len(entries))
	present := make([]bool, len(entries))
	for sqlRows.Next() {
		var row SessionSummaryRow
		var startedAt, endedAt sql.NullString
		var localModifiedAt sql.NullString
		var parentID, relationship sql.NullString
		var automated bool
		if err := sqlRows.Scan(
			&row.ID,
			&row.TranscriptRevision,
			&row.syncMarker,
			&localModifiedAt,
			&row.Project,
			&row.Machine,
			&row.Agent,
			&row.Cwd,
			&row.StartFolder,
			&row.GitBranch,
			&startedAt,
			&endedAt,
			&row.MessageCount,
			&row.UserMessageCount,
			&automated,
			&parentID,
			&relationship,
			&row.TotalOutputTokens,
			&row.PeakContextTokens,
			&row.HasTotalOutputTokens,
			&row.HasPeakContextTokens,
		); err != nil {
			return nil, fmt.Errorf("scanning hydrated session summary export: %w", err)
		}
		idx, ok := indexByID[row.ID]
		if !ok {
			continue
		}
		row.LastActivityAt = entries[idx].lastActivityAt
		row.lastActivitySort = entries[idx].lastActivitySort
		finishSessionSummaryRow(&row, startedAt, localModifiedAt, endedAt, parentID, relationship, automated)
		row.ModelUsage = emptySessionModelUsage()
		out[idx] = row
		present[idx] = true
	}
	if err := sqlRows.Err(); err != nil {
		return nil, fmt.Errorf("iterating hydrated session summary export: %w", err)
	}
	compacted := out[:0]
	for i, ok := range present {
		if ok {
			compacted = append(compacted, out[i])
		}
	}
	return compacted, nil
}

func finishSessionSummaryRow(
	row *SessionSummaryRow,
	startedAt, localModifiedAt, endedAt, parentID, relationship sql.NullString,
	automated bool,
) {
	row.StartedAt = usagedb.NullStringPtr(startedAt)
	row.LocalModifiedAt = usagedb.NullStringPtr(localModifiedAt)
	row.EndedAt = usagedb.NullStringPtr(endedAt)
	row.DurationSeconds = sessionExportDurationSeconds(
		row.StartedAt, row.EndedAt, row.LastActivityAt)
	row.TurnCount = row.UserMessageCount
	row.ParentSessionID = usagedb.NullStringPtr(parentID)
	row.RelationshipType = nonEmptyNullStringPtr(relationship)
	row.Classification = export.SessionClassificationInteractive
	if automated {
		row.Classification = export.SessionClassificationAutomated
	}
	row.IsAutomated = row.Classification ==
		export.SessionClassificationAutomated
}

func attachSessionExportAssistantCounts(
	ctx context.Context, q db.SessionExportQuerier, rows []SessionSummaryRow,
) error {
	if len(rows) == 0 {
		return nil
	}
	placeholders, args := db.InPlaceholders(sessionExportIDs(rows))
	return attachSessionExportAssistantCountsWhere(
		ctx, q, rows,
		`session_id IN `+placeholders+` AND role = 'assistant' AND is_system = 0`,
		args,
	)
}

func attachSessionExportAssistantCountsWhere(
	ctx context.Context,
	q db.SessionExportQuerier,
	rows []SessionSummaryRow,
	where string,
	args []any,
) error {
	indexByID := make(map[string]int, len(rows))
	for i := range rows {
		indexByID[rows[i].ID] = i
	}
	sqlRows, err := q.QueryContext(ctx,
		`SELECT session_id, COUNT(*)
		 FROM messages
		 WHERE `+where+`
		 GROUP BY session_id`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("querying session export assistant counts: %w", err)
	}
	defer sqlRows.Close()
	for sqlRows.Next() {
		var sessionID string
		var count int
		if err := sqlRows.Scan(&sessionID, &count); err != nil {
			return fmt.Errorf("scanning session export assistant count: %w", err)
		}
		if idx, ok := indexByID[sessionID]; ok {
			rows[idx].AssistantMessageCount = count
		}
	}
	if err := sqlRows.Err(); err != nil {
		return fmt.Errorf("iterating session export assistant counts: %w", err)
	}
	return nil
}

func sessionExportFingerprintRows(
	ctx context.Context,
	q db.SessionExportQuerier,
	label string,
	query string,
	args []any,
) (int, string, hash.Hash, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, "", nil, fmt.Errorf("querying %s: %w", label, err)
	}
	defer rows.Close()

	h := sha256.New()
	var count int
	for rows.Next() {
		var id, activity string
		var activitySort float64
		if err := rows.Scan(&id, &activity, &activitySort); err != nil {
			return 0, "", nil, fmt.Errorf("scanning %s: %w", label, err)
		}
		count++
		writeSessionExportFingerprintRow(h, activitySort, activity, id)
	}
	if err := rows.Err(); err != nil {
		return 0, "", nil, fmt.Errorf("iterating %s: %w", label, err)
	}
	return count, hex.EncodeToString(h.Sum(nil)), h, nil
}

func extendSessionExportPrefixFingerprint(
	h hash.Hash, count int, rows []SessionSummaryRow,
) (int, string) {
	for i := range rows {
		count++
		writeSessionExportFingerprintRow(
			h, rows[i].lastActivitySort, rows[i].LastActivityAt, rows[i].ID)
	}
	return count, hex.EncodeToString(h.Sum(nil))
}

func writeSessionExportFingerprintRow(
	h hash.Hash, activitySort float64, activity, id string,
) {
	var buf [64]byte
	h.Write(strconv.AppendFloat(buf[:0], activitySort, 'f', 17, 64))
	h.Write([]byte{0})
	h.Write([]byte(activity))
	h.Write([]byte{0})
	h.Write([]byte(id))
	h.Write([]byte{0})
}

func sessionExportRowsQuery(
	source sessionExportActivitySource,
	where string,
	args []any,
	watermarkSort float64,
	cursor sessionExportCursorPayload,
	limit int,
) (string, []any) {
	queryArgs := append([]any{}, args...)
	activityAtColumn := sessionExportLastActivityExpr()
	activitySortColumn := sessionExportLastActivitySortExpr()
	idColumn := "sessions.id"
	from := "sessions"
	orderBy := "last_activity_sort DESC, sessions.id ASC"
	cursorWhere := where + " AND " + activitySortColumn + " <= ?"
	if source.materialized {
		// _export_activity_sort already contains the exact filtered snapshot,
		// so drive from its activity index and look up sessions by primary key.
		activityAtColumn = "activity.last_activity_at"
		activitySortColumn = "activity.last_activity_sort"
		idColumn = "activity.id"
		from = sessionExportActivityTable +
			" AS activity INDEXED BY " + sessionExportActivityIndex +
			"\nCROSS JOIN sessions ON sessions.id = activity.id"
		orderBy = "activity.last_activity_sort DESC, activity.id ASC"
		queryArgs = nil
		cursorWhere = activitySortColumn + " <= ?"
	}
	queryArgs = append(queryArgs, watermarkSort)
	if cursor.LastActivityAt != "" || cursor.LastID != "" {
		cursorWhere += " AND ((" + activitySortColumn + " < ?) OR (" +
			activitySortColumn + " = ? AND " + idColumn + " > ?))"
		queryArgs = append(queryArgs,
			cursor.LastActivitySort, cursor.LastActivitySort, cursor.LastID)
	}
	if cursor.Order == sessionExportIDOrder {
		from = "sessions"
		idColumn = "sessions.id"
		activityAtColumn = sessionExportLastActivityExpr()
		activitySortColumn = sessionExportLastActivitySortExpr()
		cursorWhere = where + " AND sessions.created_at <= ? AND sessions.id > ?"
		queryArgs = append(append([]any{}, args...), cursor.Watermark, cursor.LastID)
		orderBy = "sessions.id ASC"
	}
	queryArgs = append(queryArgs, limit+1)
	activityCols := "\n\t" + activityAtColumn + " AS last_activity_at,\n\t" +
		activitySortColumn + " AS last_activity_sort,"
	query := `
SELECT
	` + sessionExportBaseColumnsSQL(idColumn, "sessions.start_cwd", activityCols) + `
FROM ` + from + `
WHERE ` + cursorWhere + `
ORDER BY ` + orderBy + `
LIMIT ?`
	return query, queryArgs
}

func (store *Export) querySessionExportRowsFrom(
	ctx context.Context,
	q db.SessionExportQuerier,
	where string,
	args []any,
	watermarkSort float64,
	cursor sessionExportCursorPayload,
	limit int,
	source sessionExportActivitySource,
) ([]SessionSummaryRow, error) {
	query, queryArgs := sessionExportRowsQuery(
		source, where, args, watermarkSort, cursor, limit,
	)
	if source.observe != nil {
		source.observe(query, append([]any(nil), queryArgs...))
	}

	sqlRows, err := q.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("querying session summary export: %w", err)
	}
	defer sqlRows.Close()

	out := []SessionSummaryRow{}
	for sqlRows.Next() {
		var row SessionSummaryRow
		var startedAt, endedAt sql.NullString
		var localModifiedAt sql.NullString
		var parentID, relationship sql.NullString
		var automated bool
		if err := sqlRows.Scan(
			&row.ID,
			&row.TranscriptRevision,
			&row.syncMarker,
			&localModifiedAt,
			&row.Project,
			&row.Machine,
			&row.Agent,
			&row.Cwd,
			&row.StartFolder,
			&row.GitBranch,
			&startedAt,
			&endedAt,
			&row.LastActivityAt,
			&row.lastActivitySort,
			&row.MessageCount,
			&row.UserMessageCount,
			&automated,
			&parentID,
			&relationship,
			&row.TotalOutputTokens,
			&row.PeakContextTokens,
			&row.HasTotalOutputTokens,
			&row.HasPeakContextTokens,
		); err != nil {
			return nil, fmt.Errorf("scanning session summary export: %w", err)
		}
		finishSessionSummaryRow(&row, startedAt, localModifiedAt, endedAt, parentID, relationship, automated)
		row.ModelUsage = emptySessionModelUsage()
		out = append(out, row)
	}
	if err := sqlRows.Err(); err != nil {
		return nil, fmt.Errorf("iterating session summary export: %w", err)
	}
	return out, nil
}

func attachSessionExportPlanUsage(
	ctx context.Context, q db.SessionExportQuerier, rows []SessionSummaryRow,
) error {
	if len(rows) == 0 {
		return nil
	}
	placeholders, args := db.InPlaceholders(sessionExportIDs(rows))
	return attachSessionExportPlanUsageQuery(
		ctx, q, rows,
		`SELECT session_id, `+db.SessionPlanUsageColumns+` FROM session_plan_usage
		WHERE session_id IN `+placeholders,
		args, len(rows),
	)
}

func attachSessionExportPlanUsageQuery(
	ctx context.Context,
	q db.SessionExportQuerier,
	rows []SessionSummaryRow,
	query string,
	args []any,
	mapCap int,
) error {
	planRows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("querying session export plan usage: %w", err)
	}
	defer planRows.Close()
	byID := make(map[string]*db.SessionPlanUsage, mapCap)
	for planRows.Next() {
		sessionID, p, err := scanSessionIDAndPlanUsage(planRows)
		if err != nil {
			return fmt.Errorf("scanning session export plan usage: %w", err)
		}
		byID[sessionID] = p
	}
	if err := planRows.Err(); err != nil {
		return fmt.Errorf("iterating session export plan usage: %w", err)
	}
	for i := range rows {
		p := byID[rows[i].ID]
		rows[i].PlanUsage = p.PlanUsageView()
		rows[i].CaptureCoverage = p.CaptureCoverageView()
		// A codex-cloud session without usage events is billed as plan
		// usage, so it has no token or cost figures to export, not zero
		// ones. That holds before its first plan usage row is stored too.
		planOnly := p != nil || rows[i].Agent == string(parser.AgentCodexCloud)
		if planOnly && rows[i].ModelUsage != nil && len(rows[i].ModelUsage.Models) == 0 {
			rows[i].ModelUsage = nil
		}
	}
	return nil
}

// scanSessionIDAndPlanUsage reads one row selected as session_id followed
// by SessionPlanUsageColumns.
func scanSessionIDAndPlanUsage(rows *sql.Rows) (string, *db.SessionPlanUsage, error) {
	var sessionID string
	p, err := db.ScanSessionPlanUsage(func(dest ...any) error {
		return rows.Scan(append([]any{&sessionID}, dest...)...)
	})
	return sessionID, p, err
}

func (store *Export) attachSessionExportWorktreesWithCache(
	ctx context.Context, q db.SessionExportQuerier, rows []SessionSummaryRow,
	txCache *sessionExportTxCache,
) error {
	if len(rows) == 0 {
		return nil
	}
	var byProjectMachine map[string]map[string]sessionExportWorktreeValue
	if txCache != nil && txCache.allPages && txCache.worktreesLoaded {
		byProjectMachine = txCache.worktrees
	} else {
		var labels []string
		if txCache == nil || !txCache.allPages {
			labels = db.SortedKeys(sessionExportProjectLabels(rows))
		}
		var err error
		byProjectMachine, err = listSessionExportWorktreeIndex(ctx, q, labels)
		if err != nil {
			return err
		}
		if txCache != nil && txCache.allPages {
			txCache.worktrees = byProjectMachine
			txCache.worktreesLoaded = true
		}
	}
	if len(byProjectMachine) == 0 {
		return nil
	}
	for i := range rows {
		byRoot := byProjectMachine[rows[i].Project+"\x00"+rows[i].Machine]
		if len(byRoot) == 0 {
			continue
		}
		if wt, ok := sessionExportWorktreeForRow(rows[i], byRoot); ok {
			w := wt
			rows[i].Worktree = &w
		}
	}
	return nil
}

func sessionExportWorktreeKeyForGOOS(cleanPath, goos string) string {
	if goos == "windows" {
		return strings.ToLower(cleanPath)
	}
	return cleanPath
}

// listSessionExportWorktreeIndex indexes worktree observations by
// (project, machine) -> cleaned root path -> first candidate in deterministic
// SQL order so per-session matching walks ancestor directories in O(depth).
func listSessionExportWorktreeIndex(
	ctx context.Context, q db.SessionExportQuerier, labels []string,
) (map[string]map[string]sessionExportWorktreeValue, error) {
	return listSessionExportWorktreeIndexForGOOS(ctx, q, labels, runtime.GOOS)
}

func listSessionExportWorktreeIndexForGOOS(
	ctx context.Context, q db.SessionExportQuerier, labels []string, goos string,
) (map[string]map[string]sessionExportWorktreeValue, error) {
	out := make(map[string]map[string]sessionExportWorktreeValue)
	loadChunk := func(chunk []string) error {
		query := `SELECT project, machine, root_path, worktree_name, worktree_root_path
			FROM project_identity_observations
			WHERE (worktree_name != '' OR worktree_root_path != '')`
		var args []any
		if len(chunk) > 0 {
			var placeholders string
			placeholders, args = db.InPlaceholders(chunk)
			query += ` AND project IN ` + placeholders
		}
		query += ` ORDER BY project, machine, root_path, git_remote`
		sqlRows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("listing project identity observations: %w", err)
		}
		defer sqlRows.Close()
		for sqlRows.Next() {
			var project, machine, rootPath, wtName, wtRoot string
			if err := sqlRows.Scan(&project, &machine, &rootPath, &wtName, &wtRoot); err != nil {
				return fmt.Errorf("scanning project identity observation: %w", err)
			}
			key := project + "\x00" + machine
			byRoot := out[key]
			if byRoot == nil {
				byRoot = make(map[string]sessionExportWorktreeValue)
				out[key] = byRoot
			}
			val := sessionExportWorktreeValue{name: wtName, rootPath: wtRoot}
			for _, root := range [2]string{wtRoot, rootPath} {
				if root == "" {
					continue
				}
				clean := sessionExportWorktreeKeyForGOOS(filepath.Clean(root), goos)
				if _, exists := byRoot[clean]; !exists {
					byRoot[clean] = val
				}
			}
		}
		return sqlRows.Err()
	}
	if labels == nil {
		if err := loadChunk(nil); err != nil {
			return nil, err
		}
		return out, nil
	}
	if len(labels) == 0 {
		return out, nil
	}
	if err := db.QueryChunked(labels, loadChunk); err != nil {
		return nil, err
	}
	return out, nil
}

const (
	sessionExportFolderCursorVersion   = 9
	sessionExportIDFolderCursorVersion = 10
)

func (store *Export) encodeSessionExportCursor(c sessionExportCursorPayload) (string, error) {
	if len(c.Filters.StartFolders) > 0 {
		if c.Order == sessionExportIDOrder {
			c.SchemaVersion = sessionExportIDFolderCursorVersion
		} else {
			c.SchemaVersion = sessionExportFolderCursorVersion
		}
	}
	data, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode session export cursor: %w", err)
	}

	store.CursorMu.RLock()
	mac := hmac.New(sha256.New, store.CursorSecret)
	store.CursorMu.RUnlock()

	mac.Write(data)
	sig := mac.Sum(nil)
	return base64.RawURLEncoding.EncodeToString(data) + "." +
		base64.RawURLEncoding.EncodeToString(sig), nil
}

func (store *Export) decodeSessionExportCursor(
	s string,
) (sessionExportCursorPayload, error) {
	parts := strings.Split(s, ".")
	if len(parts) != 2 {
		return sessionExportCursorPayload{},
			fmt.Errorf("%w: invalid format", listingdb.ErrInvalidCursor)
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return sessionExportCursorPayload{},
			fmt.Errorf("%w: invalid payload: %w", listingdb.ErrInvalidCursor, err)
	}
	var payload sessionExportCursorPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return sessionExportCursorPayload{},
			fmt.Errorf("%w: invalid json: %w", listingdb.ErrInvalidCursor, err)
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return sessionExportCursorPayload{},
			fmt.Errorf("%w: invalid signature encoding: %w", listingdb.ErrInvalidCursor, err)
	}
	store.CursorMu.RLock()
	mac := hmac.New(sha256.New, store.CursorSecret)
	store.CursorMu.RUnlock()

	mac.Write(data)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return sessionExportCursorPayload{},
			fmt.Errorf("%w: signature mismatch", listingdb.ErrInvalidCursor)
	}
	if (payload.Order == sessionExportOrder && payload.SchemaVersion != 0 && payload.SchemaVersion != sessionExportFolderCursorVersion) || (payload.Order == sessionExportIDOrder && payload.SchemaVersion != export.SessionSummaryIDOrderSchemaVersion && payload.SchemaVersion != sessionExportIDFolderCursorVersion) {
		return sessionExportCursorPayload{}, fmt.Errorf("%w: unsupported cursor version", ErrSessionExportCursorConflict)
	}
	return payload, nil
}

func sessionExportFilters(f db.SessionFilter) sessionExportCursorFilters {
	f = canonicalSessionExportFilter(f)
	return sessionExportCursorFilters{
		Project:              f.Project,
		ExcludeProject:       f.ExcludeProject,
		Machine:              f.Machine,
		StartFolders:         append([]string(nil), f.StartFolders...),
		GitBranch:            f.GitBranch,
		Agent:                f.Agent,
		Date:                 f.Date,
		DateFrom:             f.DateFrom,
		DateTo:               f.DateTo,
		Timezone:             f.Timezone,
		ActiveSince:          f.ActiveSince,
		MinMessages:          f.MinMessages,
		MaxMessages:          f.MaxMessages,
		MinUserMessages:      f.MinUserMessages,
		ExcludeOneShot:       f.ExcludeOneShot,
		ExcludeAutomated:     f.ExcludeAutomated,
		AutomatedScope:       f.AutomatedScope,
		IncludeChildren:      f.IncludeChildren,
		IncludeOrphans:       f.IncludeOrphans,
		Outcome:              append([]string(nil), f.Outcome...),
		HealthGrade:          append([]string(nil), f.HealthGrade...),
		MinToolFailures:      cloneIntPtr(f.MinToolFailures),
		HasSecret:            f.HasSecret,
		Starred:              f.Starred,
		SecretsRulesVersions: append([]string(nil), f.SecretsRulesVersions...),
		Termination:          f.Termination,
	}
}

func sessionExportFilterFromCursor(f sessionExportCursorFilters) db.SessionFilter {
	return canonicalSessionExportFilter(db.SessionFilter{
		Project:              f.Project,
		ExcludeProject:       f.ExcludeProject,
		Machine:              f.Machine,
		StartFolders:         append([]string(nil), f.StartFolders...),
		GitBranch:            f.GitBranch,
		Agent:                f.Agent,
		Date:                 f.Date,
		DateFrom:             f.DateFrom,
		DateTo:               f.DateTo,
		Timezone:             f.Timezone,
		ActiveSince:          f.ActiveSince,
		MinMessages:          f.MinMessages,
		MaxMessages:          f.MaxMessages,
		MinUserMessages:      f.MinUserMessages,
		ExcludeOneShot:       f.ExcludeOneShot,
		AutomatedScope:       f.AutomatedScope,
		IncludeChildren:      f.IncludeChildren,
		IncludeOrphans:       f.IncludeOrphans,
		Outcome:              append([]string(nil), f.Outcome...),
		HealthGrade:          append([]string(nil), f.HealthGrade...),
		MinToolFailures:      cloneIntPtr(f.MinToolFailures),
		HasSecret:            f.HasSecret,
		Starred:              f.Starred,
		SecretsRulesVersions: append([]string(nil), f.SecretsRulesVersions...),
		Termination:          f.Termination,
	})
}

func canonicalSessionExportFilter(f db.SessionFilter) db.SessionFilter {
	f.StartFolders = slices.Clone(f.StartFolders)
	slices.Sort(f.StartFolders)
	f.StartFolders = slices.Compact(f.StartFolders)
	f.Project = strings.TrimSpace(f.Project)
	f.ExcludeProject = strings.TrimSpace(f.ExcludeProject)
	f.Machine = canonicalCSVFilter(f.Machine)
	f.GitBranch = canonicalBranchListFilter(f.GitBranch)
	f.Agent = canonicalCSVFilter(f.Agent)
	f.Date = strings.TrimSpace(f.Date)
	f.DateFrom = strings.TrimSpace(f.DateFrom)
	f.DateTo = strings.TrimSpace(f.DateTo)
	if timezone, err := db.NormalizeSessionTimezone(f.Timezone); err == nil {
		if timezone == "UTC" {
			// Preserve the existing cursor wire form while treating an
			// explicit UTC filter as equivalent to the omitted UTC default.
			f.Timezone = ""
		} else {
			f.Timezone = timezone
		}
	} else {
		f.Timezone = strings.TrimSpace(f.Timezone)
	}
	f.ActiveSince = strings.TrimSpace(f.ActiveSince)
	f.AutomatedScope = db.NormalizeAutomatedScope(f.AutomatedScope, f.ExcludeAutomated)
	f.ExcludeAutomated = false
	f.Outcome = canonicalStringSliceFilter(f.Outcome)
	f.HealthGrade = canonicalStringSliceFilter(f.HealthGrade)
	f.SecretsRulesVersions = canonicalStringSliceFilter(f.SecretsRulesVersions)
	f.Termination = strings.TrimSpace(f.Termination)
	if f.Termination == "all" {
		f.Termination = ""
	}
	f.OrderBy = ""
	return f
}

func canonicalCSVFilter(s string) string {
	parts := db.SplitCSV(s)
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func canonicalBranchListFilter(s string) string {
	parts := strings.Split(s, db.BranchListSep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return strings.Join(out, db.BranchListSep)
}

func canonicalStringSliceFilter(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func sessionExportFiltersEqual(
	a, b sessionExportCursorFilters,
) (bool, error) {
	aj, err := json.Marshal(a)
	if err != nil {
		return false, fmt.Errorf("encode session export filters: %w", err)
	}
	bj, err := json.Marshal(b)
	if err != nil {
		return false, fmt.Errorf("encode session export filters: %w", err)
	}
	return string(aj) == string(bj), nil
}

func sessionExportLastActivityExpr() string {
	return usagedb.SessionExportLastActivityExprFor("sessions")
}

func sessionExportLastActivitySortExpr() string {
	return sessionExportLastActivitySortExprFor("sessions")
}

func sessionExportLastActivitySortExprFor(sessionAlias string) string {
	messageActivity := "(SELECT MAX(julianday(NULLIF(m.timestamp, ''))) " +
		"FROM messages m WHERE m.session_id = " + sessionAlias + ".id)"
	return "COALESCE(julianday(NULLIF(" + sessionAlias + ".ended_at, '')), " +
		messageActivity + ", julianday(NULLIF(" + sessionAlias + ".started_at, '')), " +
		"julianday(" + sessionAlias + ".created_at))"
}

func sessionExportProjectLabels(rows []SessionSummaryRow) map[string]struct{} {
	labels := make(map[string]struct{})
	for _, row := range rows {
		labels[row.Project] = struct{}{}
	}
	return labels
}

func sessionExportIDs(rows []SessionSummaryRow) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

func emptySessionModelUsage() *usagedb.SessionModelUsage {
	return &usagedb.SessionModelUsage{
		Models:  []string{},
		HasCost: false,
		ByModel: map[string]usagedb.SessionModelUsageBreakdown{},
	}
}

func nonEmptyNullStringPtr(v sql.NullString) *string {
	if !v.Valid || v.String == "" {
		return nil
	}
	return &v.String
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func sessionExportWorktreeForRow(
	row SessionSummaryRow,
	byCleanRoot map[string]sessionExportWorktreeValue,
) (SessionExportWorktree, bool) {
	return sessionExportWorktreeForRowForGOOS(row, byCleanRoot, runtime.GOOS)
}

func sessionExportWorktreeForRowForGOOS(
	row SessionSummaryRow,
	byCleanRoot map[string]sessionExportWorktreeValue,
	goos string,
) (SessionExportWorktree, bool) {
	cwd := filepath.Clean(row.Cwd)
	if cwd == "." {
		return SessionExportWorktree{}, false
	}
	for dir := cwd; ; {
		if best, ok := byCleanRoot[sessionExportWorktreeKeyForGOOS(dir, goos)]; ok {
			return SessionExportWorktree{
				Name:     db.OptionalStringPtr(best.name),
				RootPath: db.OptionalStringPtr(best.rootPath),
			}, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return SessionExportWorktree{}, false
		}
		dir = parent
	}
}

func sessionExportDurationSeconds(
	startedAt, endedAt *string, lastActivityAt string,
) *int64 {
	if startedAt == nil || *startedAt == "" {
		return nil
	}
	endAt := lastActivityAt
	if endedAt != nil && *endedAt != "" {
		endAt = *endedAt
	}
	if endAt == "" {
		return nil
	}
	start, err := time.Parse(time.RFC3339Nano, *startedAt)
	if err != nil {
		return nil
	}
	end, err := time.Parse(time.RFC3339Nano, endAt)
	if err != nil || end.Before(start) {
		return nil
	}
	seconds := int64(end.Sub(start).Seconds())
	return &seconds
}
