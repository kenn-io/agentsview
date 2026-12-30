package service

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	stdsync "sync"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/recalldb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/integrations/docbank"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/antigravity"
	"go.kenn.io/agentsview/internal/parser/cursor"
	"go.kenn.io/agentsview/internal/parser/visualstudio"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/sessionwatch"
	"go.kenn.io/agentsview/internal/signals"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/t3code"
	"go.kenn.io/agentsview/internal/timeutil"
	"golang.org/x/sync/errgroup"
)

// directBackend implements SessionService by wrapping a archivedb.Store
// and, optionally, a *sync.Engine + local *archivedb.DB for on-demand
// syncs. When local or engine is nil (e.g. the `pg serve` read
// daemon), Sync returns db.ErrReadOnly.
//
// The db field services all read methods through the Store
// interface, so the same type works for both SQLite and the PG
// read store. The local field holds the same *archivedb.DB when present
// and exposes file_path-keyed helpers that aren't on the Store
// interface (GetSessionFilePath, Reader). Structural nil checks
// on local+engine replace runtime type assertions.
type directBackend struct {
	docbank *docbank.Client
	// fileLookupBudget bounds all Docbank lookups of one request.
	fileLookupBudget time.Duration
	t3State          string
	modelGroups      ModelGroups
	db               archivedb.Store
	local            *archivedb.DB
	engine           *sync.Engine
	evidenceSource   string
	skipUnindexed    bool
	// localMachine names the machine whose project mapping rules resolve a
	// directory when there is no sync engine to ask.
	localMachine   string
	memoryStatusMu stdsync.Mutex
	memoryStatus   MemoryStatus
	memoryStatusAt time.Time
}

// NewDirectBackend returns a full read/write SessionService
// backed by a local SQLite store and optional sync engine. When
// engine is nil, Sync returns db.ErrReadOnly but reads still
// work. Use NewReadOnlyBackend for stores that are not *archivedb.DB
// (e.g. a PostgreSQL reader).
func NewDirectBackend(d *archivedb.DB, engine *sync.Engine, opts ...DirectBackendOption) SessionService {
	b := &directBackend{db: d, local: d, engine: engine, evidenceSource: newEvidenceSource()}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// NewReadOnlyBackend returns a read-only SessionService over any
// archivedb.Store (e.g. a PostgreSQL reader used by `pg serve`). Sync
// returns db.ErrReadOnly unconditionally.
func NewReadOnlyBackend(d archivedb.Store, opts ...DirectBackendOption) SessionService {
	b := &directBackend{db: d, evidenceSource: newEvidenceSource()}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// DirectBackendOption configures a direct or read-only backend.
type DirectBackendOption func(*directBackend)

// WithoutUnindexedSync keeps Sync by ID from indexing a session the archive
// has never stored, for servers that don't collect sessions.
func WithoutUnindexedSync() DirectBackendOption {
	return func(b *directBackend) { b.skipUnindexed = true }
}

// WithModelGroups configures model filters and optional display grouping.
func WithModelGroups(groups ModelGroups) DirectBackendOption {
	return func(b *directBackend) { b.modelGroups = groups }
}

// newEvidenceSource returns a random ID for this backend instance, so a
// continuation cannot be replayed against a different archive or server.
func newEvidenceSource() string { return rand.Text() }

func (b *directBackend) SupportsRecallQueries() bool { return b.local != nil }

// LocalContentScan reports whether this service searches a local SQLite archive.
func (b *directBackend) LocalContentScan() bool { return b.local != nil }

func (b *directBackend) MemoryStatus(ctx context.Context) (MemoryStatus, error) {
	status, err := b.computeMemoryStatus(ctx)
	if err != nil {
		return MemoryStatus{}, err
	}
	b.memoryStatusMu.Lock()
	b.memoryStatus = status
	b.memoryStatusAt = time.Now()
	b.memoryStatusMu.Unlock()
	return status, nil
}

func (b *directBackend) computeMemoryStatus(ctx context.Context) (MemoryStatus, error) {
	now := time.Now().UTC()
	backend := "unknown"
	if named, ok := b.db.(db.MemoryBackendNamer); ok {
		backend = named.MemoryBackendName()
	}
	archive := MemoryArchiveStatus{Backend: backend, ReadOnly: b.db.ReadOnly()}
	if b.local != nil {
		identity, err := b.local.GetSyncState(ctx, "artifact_local_installation_id")
		if err != nil {
			return MemoryStatus{}, fmt.Errorf("read memory archive identity: %w", err)
		}
		archive.Identity = identity
	}
	// Every production Store supports bounded substring and terms content
	// search even when its optional FTS index is absent.
	lexical := MemoryCapabilityStatus{Status: MemoryReady}
	semantic := MemoryVectorStatus{Status: MemoryUnknown, Reason: "status_unsupported"}
	if provider, ok := b.db.(db.SemanticReadinessProvider); ok {
		status, err := provider.SemanticReadiness(ctx)
		if err != nil {
			return MemoryStatus{}, fmt.Errorf("read semantic readiness: %w", err)
		}
		semantic = vectorStatusFromDB(status)
	} else if !b.db.HasSemantic() {
		semantic = MemoryVectorStatus{Status: MemoryUnavailable, Reason: "not_configured"}
	}
	return MemoryStatus{
		Status:     aggregateMemoryStatus(lexical, semantic),
		ObservedAt: now,
		Archive:    archive,
		Lexical:    lexical,
		Semantic:   semantic,
		Sources: MemorySourceStatus{
			Status: MemoryUnknown, Reason: "source_telemetry_unavailable",
		},
	}, nil
}

const memorySearchStatusTTL = 30 * time.Second

func (b *directBackend) memoryStatusForSearch(
	ctx context.Context,
) (MemoryStatus, error) {
	b.memoryStatusMu.Lock()
	if !b.memoryStatusAt.IsZero() && time.Since(b.memoryStatusAt) < memorySearchStatusTTL {
		status := b.memoryStatus
		b.memoryStatusMu.Unlock()
		return status, nil
	}
	b.memoryStatusMu.Unlock()
	status, err := b.computeMemoryStatus(ctx)
	if err != nil {
		return MemoryStatus{}, err
	}
	b.memoryStatusMu.Lock()
	b.memoryStatus = status
	b.memoryStatusAt = time.Now()
	b.memoryStatusMu.Unlock()
	return status, nil
}

func (b *directBackend) MachineLabels(
	ctx context.Context,
) (MachineLabelCatalog, error) {
	labels, err := b.db.GetMachineLabels(ctx)
	if err != nil {
		return nil, err
	}
	return MachineLabelCatalog(labels), nil
}

func (b *directBackend) Get(
	ctx context.Context, id string,
) (*SessionDetail, error) {
	// Plan usage is keyed by the same exact ID, so a networked store loads
	// it alongside the session. A missing or failed session read still wins
	// over its result.
	var planUsage *db.SessionPlanUsage
	var planErr error
	loadPlan := func() { planUsage, planErr = b.db.GetSessionPlanUsage(ctx, id) }
	var s *db.Session
	var err error
	if readsOverlap(b.db) {
		planDone := make(chan struct{})
		go func() {
			defer close(planDone)
			loadPlan()
		}()
		s, err = b.db.GetSession(ctx, id)
		<-planDone
	} else {
		s, err = b.db.GetSession(ctx, id)
		if err == nil && s != nil {
			loadPlan()
		}
	}
	if err != nil || s == nil {
		return nil, err
	}
	if planErr != nil {
		return nil, planErr
	}
	hideStaleSecretCount(s, secrets.ActiveRulesVersions())
	detail := buildSessionDetail(s)
	detail.PlanUsage = planUsage.PlanUsageView()
	detail.CaptureCoverage = planUsage.CaptureCoverageView()
	return detail, nil
}

func (b *directBackend) FindSessionIDsByPartial(
	ctx context.Context, partial string, limit int,
) ([]string, error) {
	return b.db.FindSessionIDsByPartial(ctx, partial, limit)
}

func (b *directBackend) FindSessionIDsByRawSuffix(
	ctx context.Context, raw string, limit int,
) ([]string, error) {
	ids, err := b.rawSuffixIDs(ctx, raw, limit)
	if err != nil || len(ids) > 0 || b.t3State == "" {
		return ids, err
	}
	native, err := t3code.NativeSession(ctx, b.t3State, raw)
	if err != nil {
		return nil, fmt.Errorf("t3 thread lookup: %w", err)
	}
	if native == "" {
		return ids, nil
	}
	return b.rawSuffixIDs(ctx, native, limit)
}

// rawSuffixIDs finds sessions whose ID ends in raw. An exact trashed ID must
// not resolve to another session's suffix.
func (b *directBackend) rawSuffixIDs(
	ctx context.Context, raw string, limit int,
) ([]string, error) {
	session, err := b.db.GetSessionFull(ctx, raw)
	if err != nil {
		identity, ok := errors.AsType[*db.SessionIdentityError](err)
		if !ok || identity.State != "ambiguous" {
			return nil, err
		}
	}
	if session != nil && session.ID == raw && session.DeletedAt != nil {
		return nil, db.ErrSessionTrashed
	}
	return b.db.FindSessionIDsByRawSuffix(ctx, raw, limit)
}

// buildSessionDetail wraps a db.Session with its computed health
// breakdown. The same shape is returned by GET /api/v1/sessions/{id}.
func buildSessionDetail(s *db.Session) *SessionDetail {
	detail := &SessionDetail{
		Session: *s,
		// Derive-on-read: no persisted column. Computed once here from the
		// session's agent and source_version so MarshalJSON just passes the
		// field through and the HTTP backend round-trips it.
		DecodeConfidence: antigravity.DecodeConfidence(s.Agent, s.SourceVersion),
	}
	if s.HealthScore != nil {
		result := signals.ComputeHealthScore(signals.ScoreInput{
			Outcome:                s.Outcome,
			OutcomeConfidence:      s.OutcomeConfidence,
			HasToolCalls:           s.HasToolCalls,
			FailureSignalCount:     s.ToolFailureSignalCount,
			RetryCount:             s.ToolRetryCount,
			EditChurnCount:         s.EditChurnCount,
			ConsecutiveFailMax:     s.ConsecutiveFailureMax,
			HasContextData:         s.HasContextData,
			CompactionCount:        s.CompactionCount,
			MidTaskCompactionCount: s.MidTaskCompactionCount,
			PressureMax:            s.ContextPressureMax,
			Heuristics:             persistedHeuristics(s),
		})
		detail.HealthScoreBasis = result.Basis
		detail.HealthPenalties = result.Penalties
	}
	return detail
}

func persistedHeuristics(s *db.Session) signals.HeuristicSignals {
	qs := s.StoredQualitySignals()
	if qs == nil {
		return signals.HeuristicSignals{}
	}
	return signals.HeuristicSignals{
		ShortPromptCount:            qs.ShortPromptCount,
		UnstructuredStart:           qs.UnstructuredStart,
		MissingSuccessCriteriaCount: qs.MissingSuccessCriteriaCount,
		MissingVerificationCount:    qs.MissingVerificationCount,
		DuplicatePromptCount:        qs.DuplicatePromptCount,
		NoCodeContextCount:          qs.NoCodeContextCount,
		RunawayToolLoopCount:        qs.RunawayToolLoopCount,
	}
}

func (b *directBackend) List(
	ctx context.Context, f ListFilter,
) (*SessionList, error) {
	for _, d := range []string{f.Date, f.DateFrom, f.DateTo} {
		if d != "" && !timeutil.IsValidDate(d) {
			return nil, fmt.Errorf(
				"list: invalid date %q: use YYYY-MM-DD", d,
			)
		}
	}
	if f.DateFrom != "" && f.DateTo != "" && f.DateFrom > f.DateTo {
		return nil, errors.New(
			"list: date_from must not be after date_to",
		)
	}
	if f.ActiveSince != "" && !timeutil.IsValidTimestamp(f.ActiveSince) {
		return nil, fmt.Errorf(
			"list: invalid active_since %q: use RFC3339", f.ActiveSince,
		)
	}
	timezone, err := db.NormalizeSessionTimezone(f.Timezone)
	if err != nil {
		return nil, fmt.Errorf("list: %w", err)
	}
	f.Timezone = timezone
	f.Machine, err = db.ResolveMachineFilter(ctx, b.db, f.Machine)
	if err != nil {
		return nil, err
	}
	f.Project, err = projectKeyFilter(ctx, b.db, f.Project, f.ProjectKey)
	if err != nil {
		return nil, err
	}
	if _, err := listingdb.ParseSortSpec(f.OrderBy); err != nil {
		return nil, fmt.Errorf(
			"list: invalid sort %q: %w (valid keys: %s)",
			f.OrderBy, err, strings.Join(db.SortKeys(), ", "),
		)
	}
	pr, err := db.ParsePRFilter(f.PR)
	if err != nil {
		return nil, fmt.Errorf("list: %w", err)
	}
	f.Labels, err = db.LabelFilterValues(f.Labels)
	if err != nil {
		return nil, fmt.Errorf("list: %w", err)
	}
	// Match the HTTP handler's clampLimit semantics: values over
	// MaxSessionLimit clamp to the max, not reset to the default.
	if f.Limit > db.MaxSessionLimit {
		f.Limit = db.MaxSessionLimit
	}
	if f.Limit <= 0 {
		f.Limit = db.DefaultSessionLimit
	}

	filter := listFilterToDB(f)
	filter.PR = pr
	page, err := b.db.ListSessions(ctx, filter)
	if err != nil {
		return nil, err
	}
	hideStaleSecretCounts(page.Sessions, filter.SecretsRulesVersions)
	return &SessionList{
		ExclusionCounts: page.ExclusionCounts,
		Sessions:        page.Sessions,
		NextCursor:      page.NextCursor,
		Total:           page.Total,
		ModelsAvailable: true,
	}, nil
}

// listFilterToDB mirrors the query-parameter mapping in
// internal/server/sessions.go:handleListSessions so both
// transports produce identical SessionFilter values.
func listFilterToDB(f ListFilter) db.SessionFilter {
	filter := db.SessionFilter{
		ExclusionCounts:      f.ExclusionCounts,
		IDs:                  f.IDs,
		Project:              f.Project,
		ExcludeProject:       f.ExcludeProject,
		Machine:              f.Machine,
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
		ExcludeOneShot:       !f.IncludeOneShot,
		OneShotFilterSet:     f.OneShotFilterSet,
		AutomatedFilterSet:   f.AutomatedFilterSet,
		ExcludeAutomated:     !f.IncludeAutomated,
		IncludeChildren:      f.IncludeChildren,
		Flat:                 f.Flat,
		IncludeSource:        f.IncludeSource,
		Cursor:               f.Cursor,
		Limit:                f.Limit,
		MinToolFailures:      f.MinToolFailures,
		HasSecret:            f.HasSecret,
		Starred:              f.Starred,
		Labels:               f.Labels,
		Model:                f.Model,
		SecretsRulesVersions: secrets.ActiveRulesVersions(),
	}
	// Parse the public sort spec into the structured, per-key form. The spec is
	// validated in List before this runs, so a parse error here is treated
	// defensively as the default sort. The legacy Descending param fills the
	// direction of any term that carries no explicit :asc/:desc suffix; it is
	// also carried through so an empty order_by + descending still flips the
	// implicit default recent key.
	if keys, err := listingdb.ParseSortSpec(f.OrderBy); err == nil {
		filter.Sort = listingdb.ApplyFallbackDirection(keys, f.Descending)
	}
	filter.Descending = f.Descending
	if f.Outcome != "" {
		filter.Outcome = strings.Split(f.Outcome, ",")
	}
	if f.HealthGrade != "" {
		filter.HealthGrade = strings.Split(f.HealthGrade, ",")
	}
	if f.Termination != "" {
		filter.Termination = f.Termination
	}
	return filter
}

func hideStaleSecretCounts(sessions []db.Session, activeVersions []string) {
	for i := range sessions {
		hideStaleSecretCount(&sessions[i], activeVersions)
	}
}

func hideStaleSecretCount(s *db.Session, activeVersions []string) {
	if s.SecretLeakCount == 0 {
		return
	}
	if slices.Contains(activeVersions, s.SecretsRulesVersion) {
		return
	}
	s.SecretLeakCount = 0
}

// defaultAroundSpan is the number of messages returned on each side of the
// anchor when Around is set but Before/After are omitted.
const defaultAroundSpan = 5

func (b *directBackend) Messages(
	ctx context.Context, id string, f MessageFilter,
) (*MessageList, error) {
	if f.Around != nil && (f.From != nil || f.Direction != "" || f.CompactBoundaryOnly) {
		return nil, ErrAroundMutuallyExclusive
	}
	if (f.Before != nil || f.After != nil) && f.Around == nil {
		return nil, ErrBeforeAfterRequireAround
	}
	switch f.Direction {
	case "", "asc", "desc":
	default:
		return nil, fmt.Errorf(
			"messages: invalid direction %q: must be asc or desc",
			f.Direction,
		)
	}
	asc := f.Direction != "desc"
	limit := f.Limit
	if limit <= 0 {
		limit = db.DefaultMessageLimit
	}
	if limit > db.MaxMessageLimit {
		limit = db.MaxMessageLimit
	}

	w := db.MessageWindow{Limit: limit, Asc: asc, Roles: f.Roles, CompactBoundaryOnly: f.CompactBoundaryOnly}
	if f.Around != nil {
		w.Around = f.Around
		w.Before = defaultAroundSpan
		if f.Before != nil {
			w.Before = *f.Before
		}
		w.After = defaultAroundSpan
		if f.After != nil {
			w.After = *f.After
		}
		w.Before, w.After = clampAroundSpan(w.Before, w.After)
	} else {
		// An omitted From means "newest" in descending mode and 0 in
		// ascending mode. An explicit 0 is a real ordinal and must be
		// honored in both directions.
		var from int
		switch {
		case f.From != nil:
			from = *f.From
		case !asc:
			from = math.MaxInt32
		}
		w.From = &from
	}

	revision := ""
	w.ObservedRevision = &revision
	msgs, err := b.db.GetMessagesWindow(ctx, id, w)
	if err != nil {
		return nil, err
	}
	// Every store reports the revision from the same statement or
	// snapshot as the rows, so a non-empty page arrives with its revision.
	// An empty page has no rows for the revision to describe, so it still
	// answers from one session lookup to tell "no messages" apart from
	// "session gone" on a bound read.
	boundRead := f.ExpectedRevision != "" || f.EvidenceSource != ""
	if revision == "" && (len(msgs) > 0 || boundRead) {
		before, err := b.db.GetSession(ctx, id)
		if err != nil {
			return nil, err
		}
		if before == nil && boundRead {
			return nil, fmt.Errorf("%w: cited session no longer exists", ErrSourceChanged)
		}
		if before != nil && before.TranscriptRevision != nil {
			revision = *before.TranscriptRevision
		}
		if before != nil && revision == "" && boundRead {
			return nil, ErrRevisionBoundReadUnavailable
		}
	}
	if f.ExpectedRevision != "" && f.ExpectedRevision != revision {
		return nil, fmt.Errorf("%w: transcript revision does not match", ErrSourceChanged)
	}
	if f.EvidenceSource != "" && f.EvidenceSource != b.evidenceSource {
		return nil, fmt.Errorf("%w: evidence source does not match", ErrSourceChanged)
	}
	list := &MessageList{
		Messages: msgs, Count: len(msgs), TranscriptRevision: revision,
	}
	if revision != "" {
		list.EvidenceSource = b.evidenceSource
	}
	if len(msgs) > 0 {
		first := msgs[0].Ordinal
		last := msgs[len(msgs)-1].Ordinal
		list.FirstOrdinal = &first
		list.LastOrdinal = &last
	}
	return list, nil
}

// clampAroundSpan bounds a requested Before/After pair for an around window
// so the resulting response (before + after + 1 anchor row) can never exceed
// db.MaxMessageLimit, the same cap the linear path silently clamps Limit to
// (see the limit clamp a few lines up in Messages). Negative values
// (reachable via a direct SessionService caller or a negative CLI/API flag)
// are floored to 0 first, matching the floor the db layer already applies
// via max(w.Before, 0).
//
// Before and After share one budget rather than each independently capping
// to the max (which would still let the combined window reach ~2x the max),
// so an oversized request on one side (e.g. before=10^9) must not be able to
// starve a modest request on the other side down toward zero. This is a
// two-sided water-fill: a side asking for at most its fair (even) share of
// the budget gets exactly what it asked for, and the other side absorbs
// whatever budget remains; only when both sides exceed their fair share
// does the budget get split evenly between them.
func clampAroundSpan(before, after int) (int, int) {
	if before < 0 {
		before = 0
	}
	if after < 0 {
		after = 0
	}
	const budget = db.MaxMessageLimit - 1 // reserve the anchor row
	// Compare each side against budget individually rather than summing
	// before+after: before and after are untrusted ints (reachable via a
	// direct SessionService caller or the API), and before+after can
	// overflow and wrap negative when either side is near math.MaxInt,
	// which would slip an unbounded window past this cap.
	if before <= budget && after <= budget-before {
		return before, after
	}
	fairShare := budget / 2
	switch {
	case before <= fairShare:
		after = budget - before
	case after <= fairShare:
		before = budget - after
	default:
		before = fairShare
		after = budget - fairShare
	}
	return before, after
}

// ProviderToolCalls lists a message's calls as its agent made them. A patch over
// several files is stored as one row per file with the same ID and input, and
// its result can be on any of them.
func ProviderToolCalls(rows []db.ToolCall) []db.ToolCall {
	return joinPatchRows(rows, func(row db.ToolCall) patchRowKey {
		return patchRowKey{name: row.ToolName, id: row.ToolUseID, input: row.InputJSON}
	}, func(call *db.ToolCall, row db.ToolCall) {
		if call.ResultContentLength == 0 {
			call.ResultContent, call.ResultContentLength = row.ResultContent, row.ResultContentLength
		}
		if len(call.ResultEvents) == 0 {
			call.ResultEvents = row.ResultEvents
		}
	})
}

// JoinListedPatches applies the rule of ProviderToolCalls to a list from a
// server before API version 94, which repeats a patch for each file.
func JoinListedPatches(rows []ToolCall) []ToolCall {
	return joinPatchRows(rows, func(row ToolCall) patchRowKey {
		return patchRowKey{row.Ordinal, row.ToolName, row.ToolUseID, row.InputJSON}
	}, func(call *ToolCall, row ToolCall) {
		if call.ResultLength == 0 {
			call.ResultLength = row.ResultLength
		}
	})
}

type patchRowKey struct {
	ordinal         int
	name, id, input string
}

func joinPatchRows[T any](rows []T, key func(T) patchRowKey, addResult func(call *T, row T)) []T {
	calls := make([]T, 0, len(rows))
	var last patchRowKey
	for _, row := range rows {
		next := key(row)
		if len(calls) > 0 && next == last && signals.PatchID(next.name, next.id) != "" {
			addResult(&calls[len(calls)-1], row)
			continue
		}
		calls, last = append(calls, row), next
	}
	return calls
}

func (b *directBackend) ToolCalls(
	ctx context.Context, id string,
) (*ToolCallList, error) {
	msgs, err := b.db.GetAllMessages(ctx, id)
	if err != nil {
		return nil, err
	}
	out := []ToolCall{}
	for _, m := range msgs {
		if m.SourceSubtype == parser.SourceSubtypeWithdrawn {
			continue
		}
		for _, tc := range ProviderToolCalls(m.ToolCalls) {
			out = append(out, ToolCall{
				Ordinal:           m.Ordinal,
				Timestamp:         m.Timestamp,
				ToolUseID:         tc.ToolUseID,
				ToolName:          tc.ToolName,
				Category:          tc.Category,
				InputJSON:         tc.InputJSON,
				SkillName:         tc.SkillName,
				SubagentSessionID: tc.SubagentSessionID,
				ResultLength:      tc.ResultContentLength,
			})
		}
	}
	return &ToolCallList{ToolCalls: out, Count: len(out)}, nil
}

func (b *directBackend) ChildSessions(
	ctx context.Context, id string,
) ([]db.Session, error) {
	children, err := b.db.GetChildSessions(ctx, id)
	if err != nil {
		return nil, err
	}
	if children == nil {
		children = []db.Session{}
	}
	return children, nil
}

func (b *directBackend) RecentFileActivity(
	ctx context.Context, f RecentFileActivityFilter,
) (*analyticsdb.RecentFileActivityResult, error) {
	res, err := b.db.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{
		Project:         f.Project,
		Search:          f.Search,
		Category:        f.Category,
		Limit:           f.Limit,
		Offset:          f.Offset,
		MaxCallsPerFile: recentCallsPerFile,
	})
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// Sync runs a one-off sync for the file path associated with the
// given session (or an explicit path in SyncInput.Path) and
// returns the resulting session detail. Returns db.ErrReadOnly
// when this backend was constructed without a sync engine or
// local *archivedb.DB (i.e. NewReadOnlyBackend).
func (b *directBackend) Sync(
	ctx context.Context, in SyncInput,
) (*SessionDetail, error) {
	if b.local == nil || b.engine == nil {
		return nil, db.ErrReadOnly
	}
	if in.Path == "" && in.ID == "" {
		return nil, errors.New("sync: path or id required")
	}
	if in.Path != "" && in.ID != "" {
		return nil, errors.New("sync: only one of path or id allowed")
	}
	if in.Subagents && in.ID == "" {
		return nil, errors.New("sync: subagents requires id")
	}
	if err := ValidateUsageRefresh(in); err != nil {
		return nil, err
	}
	if in.ID != "" && b.local.IsSessionTrashed(ctx, in.ID) {
		return nil, syncTrashedError(in.ID)
	}
	if in.UsageRefresh {
		if err := b.engine.TrySyncSessionWithSubagentsContext(ctx, in.ID); err != nil {
			return nil, err
		}
		return b.Get(ctx, in.ID)
	}
	if in.Subagents {
		if err := b.engine.SyncSessionWithSubagentsContext(
			ctx, in.ID,
		); err != nil {
			return nil, err
		}
		return b.Get(ctx, in.ID)
	}

	path := in.Path
	if path == "" {
		host, _ := parser.StripHostPrefix(in.ID)
		if def, ok := parser.AgentByPrefix(in.ID); host == "" && ok && def.Type == parser.AgentCodex {
			if err := b.engine.RefreshSessionByIDContext(ctx, in.ID); err != nil {
				if errors.Is(err, sync.ErrSourceFileNotFound) && b.local.GetSessionFilePath(ctx, in.ID) != "" {
					return b.Get(ctx, in.ID)
				}
				return nil, err
			}
			detail, err := b.Get(ctx, in.ID)
			if err == nil && detail == nil {
				return nil, syncSessionNotFoundError(in.ID)
			}
			return detail, err
		}
		storedPath := b.local.GetSessionFilePath(ctx, in.ID)
		if storedPath == "" {
			if b.skipUnindexed {
				return nil, noFilePathError(in.ID)
			}
			return b.syncUnindexed(ctx, in.ID)
		}
		// Visual Studio Copilot stores file_path as a
		// <traceFile>#<conversationID> virtual key. Stripping it to the
		// physical trace and syncing the path would reparse every conversation
		// in that trace, lose the requested conversation's scope, and do
		// nothing if the representative trace was deleted while the
		// conversation lives on in a sibling. The single-session path keeps the
		// conversation scope and follows it across sibling trace files.
		// S3 objects also need the single-session reader: local path discovery skips them.
		_, _, vsCopilot := visualstudio.SplitVisualStudioCopilotVirtualPath(storedPath)
		_, _, windsurf := parser.SplitWindsurfVirtualPath(storedPath)
		if host != "" || strings.HasPrefix(storedPath, "archive://") || strings.HasPrefix(storedPath, "s3://") || vsCopilot || windsurf {
			if err := b.engine.SyncSingleSessionContext(
				ctx, in.ID,
			); err != nil {
				return nil, err
			}
			return b.Get(ctx, in.ID)
		}
		path = parser.ResolveSourceFilePath(storedPath)
	}

	sourcePath := path
	if in.ID == "" {
		var err error
		path, sourcePath, err = b.resolveSyncPaths(ctx, path)
		if err != nil {
			return nil, err
		}
		file, err := os.Open(sourcePath)
		if errors.Is(err, fs.ErrPermission) {
			return nil, err
		}
		if err == nil {
			_ = file.Close()
		}
		syncErr := b.engine.SyncPathsContext(ctx, []string{sourcePath})
		resolved, err := b.resolveSessionIDByPath(ctx, path)
		if err != nil {
			return nil, cmp.Or(syncErr, err)
		}
		detail, err := b.Get(ctx, resolved)
		if err == nil && detail == nil {
			return nil, syncTrashedError(resolved)
		}
		return detail, err
	}

	_ = b.engine.SyncPathsContext(ctx, []string{sourcePath})
	id := in.ID
	detail, err := b.Get(ctx, id)
	if err != nil || detail != nil {
		return detail, err
	}
	// The requested session is gone after sync. Vibe is the only agent that
	// reassigns a session's canonical ID for an unchanged source file: a
	// fallback ID is promoted when meta.json appears, and a canonical ID is
	// demoted to the directory-name fallback when meta.json is removed or
	// becomes unparseable. For a Vibe ID, resolve the file's current session
	// and confirm it is the replacement before returning it.
	if !isVibeSessionID(id) {
		return nil, syncSessionNotFoundError(id)
	}
	resolved, err := b.resolveSessionIDByPath(ctx, path)
	if err != nil {
		return nil, err
	}
	detail, err = b.Get(ctx, resolved)
	if err != nil || detail == nil {
		if err != nil {
			return nil, err
		}
		return nil, syncSessionNotFoundError(id)
	}
	if !isVibeReplacement(id, detail) {
		return nil, syncSessionNotFoundError(id)
	}
	return detail, nil
}

func (b *directBackend) resolveSyncPaths(ctx context.Context, path string) (sessionPath, sourcePath string, err error) {
	if !filepath.IsAbs(path) {
		return "", "", fmt.Errorf("sync: %w: %q is a relative path; use the file's absolute path on the server", ErrSessionNotFound, path)
	}
	path, err = pathutil.AbsoluteInputPath(path)
	if err != nil {
		return "", "", fmt.Errorf("sync: resolving path: %w", err)
	}
	sourcePath = parser.ResolveSourceFilePath(path)
	plan, err := b.engine.PlanChangedPathsContext(ctx, []string{sourcePath})
	if err != nil {
		return "", "", fmt.Errorf("sync: classifying provider for path %q: %w", path, err)
	}
	if len(plan.Files) == 0 && len(plan.FallbackProviders) == 0 {
		return "", "", fmt.Errorf("sync: %w: %q is not a session transcript in a configured agent folder", ErrSessionNotFound, path)
	}
	return path, sourcePath, nil
}

// syncUnindexed indexes a session the archive has never seen, such as one
// started minutes ago, from the first candidate ID whose transcript is on disk.
func (b *directBackend) syncUnindexed(
	ctx context.Context, id string,
) (*SessionDetail, error) {
	for _, candidate := range parser.SessionIDCandidates(id) {
		if b.engine.FindSourceFile(ctx, candidate) == "" {
			continue
		}
		if err := b.engine.SyncSessionWithSubagentsContext(ctx, candidate); err != nil {
			return nil, err
		}
		detail, err := b.Get(ctx, candidate)
		if err != nil || detail != nil {
			return detail, err
		}
		// A provider can store a raw ID under another prefix than the one that
		// found its file, as Codebuff does for Freebuff sessions.
		if candidate != id {
			ids, err := b.db.FindSessionIDsByRawSuffix(ctx, id, 2)
			if err != nil {
				return nil, err
			}
			if len(ids) == 1 {
				if detail, err := b.Get(ctx, ids[0]); err != nil || detail != nil {
					return detail, err
				}
			}
		}
		return nil, b.syncMissingError(ctx, candidate)
	}
	return nil, noFilePathError(id)
}

func noFilePathError(id string) error {
	return fmt.Errorf("sync: no file_path recorded for session %q: %w", id, ErrSessionNotFound)
}

func syncTrashedError(id string) error {
	return fmt.Errorf("sync: %w: restore %q from Trash, then sync again", db.ErrSessionTrashed, id)
}

func syncSessionNotFoundError(id string) error {
	return fmt.Errorf("sync: session %q was not found after sync: %w", id, ErrSessionNotFound)
}

// syncMissingError explains why a session is absent after its sync.
func (b *directBackend) syncMissingError(ctx context.Context, id string) error {
	if b.local.IsSessionTrashed(ctx, id) {
		return syncTrashedError(id)
	}
	return syncSessionNotFoundError(id)
}

func isVibeSessionID(id string) bool {
	return strings.HasPrefix(id, "vibe:")
}

// isVibeReplacement reports whether detail is the Vibe session that now owns
// the requested session's source file after a canonical-ID reassignment. The
// caller resolves detail strictly by the requested session's file_path, so a
// different-ID Vibe session is the replacement regardless of direction
// (fallback->canonical when meta.json appears, canonical->fallback when it is
// removed or unparseable).
func isVibeReplacement(requestedID string, detail *SessionDetail) bool {
	return detail != nil &&
		detail.Agent == "vibe" &&
		requestedID != detail.ID
}

// resolveSessionIDByPath returns the single session id whose
// file_path equals the given absolute path or a virtual key backed
// by it. When a physical file produces multiple sessions (e.g.
// Claude forked transcripts), sync returns an ambiguity error
// instead of picking arbitrarily, so the caller can disambiguate via
// `session sync <id>`.
// Only called from Sync after it has verified b.local != nil.
func (b *directBackend) resolveSessionIDByPath(
	ctx context.Context, path string,
) (string, error) {
	q := `SELECT id FROM sessions
		WHERE file_path = ?
		ORDER BY created_at DESC`
	queryArgs := []any{path}
	// Some providers store file_path as a virtual sync key
	// <container>#<SessionID>, so an exact match on the physical container path
	// never resolves. Also match every session synced from that container;
	// multiple matches fall through to the ambiguity error below, exactly like a
	// multi-session JSONL file.
	if isVirtualSessionContainerPath(path) {
		q = `SELECT id FROM sessions
			WHERE file_path = ? OR file_path LIKE ? ESCAPE '\'
			ORDER BY created_at DESC`
		queryArgs = append(queryArgs, db.EscapeLikePattern(path)+"#%")
	}
	rows, err := b.local.Reader().QueryContext(ctx, q, queryArgs...)
	if err != nil {
		return "", fmt.Errorf(
			"sync: resolving session for path %q: %w", path, err,
		)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", fmt.Errorf(
				"sync: scanning session row for path %q: %w",
				path, err,
			)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf(
			"sync: iterating sessions for path %q: %w", path, err,
		)
	}
	switch len(ids) {
	case 0:
		return b.resolveCodexSessionIDByPath(ctx, path)
	case 1:
		return ids[0], nil
	default:
		return "", fmt.Errorf(
			"sync: %d sessions found for path %q: %v; "+
				"pass one via `session sync <id>` to disambiguate",
			len(ids), path, ids,
		)
	}
}

func (b *directBackend) resolveCodexSessionIDByPath(
	ctx context.Context, path string,
) (string, error) {
	noSession := func() (string, error) {
		return "", fmt.Errorf("sync: %w for path %q", ErrSessionNotFound, path)
	}
	uuid := parser.CodexSessionUUIDFromPath(path)
	if uuid == "" {
		return noSession()
	}
	plan, err := b.engine.PlanChangedPathsContext(ctx, []string{path})
	if err != nil {
		return "", fmt.Errorf("sync: classifying provider for path %q: %w", path, err)
	}
	codexSource := false
	for _, file := range plan.Files {
		if file.Agent != parser.AgentCodex || file.ProviderSource == nil ||
			file.ProviderSource.Provider != parser.AgentCodex ||
			parser.CodexSessionUUIDFromPath(file.Path) != uuid {
			return noSession()
		}
		codexSource = true
	}
	if !codexSource {
		return noSession()
	}
	id := parser.CodexSourceKey(parser.AgentCodex, uuid)
	session, err := b.db.GetSessionFull(ctx, id)
	if err != nil {
		return "", fmt.Errorf("sync: resolving Codex session for path %q: %w", path, err)
	}
	if session == nil {
		return noSession()
	}
	return id, nil
}

func isVirtualSessionContainerPath(path string) bool {
	return isVisualStudioCopilotVirtualContainerPath(path) ||
		isWindsurfVirtualContainerPath(path)
}

func isVisualStudioCopilotVirtualContainerPath(path string) bool {
	if parser.IsVisualStudioCopilotTraceFile(path) {
		return true
	}
	_, _, ok := visualstudio.SplitVisualStudioCopilotVirtualPath(
		parser.VisualStudioCopilotVirtualPath(path, filepath.Base(path)),
	)
	return ok
}

func isWindsurfVirtualContainerPath(path string) bool {
	_, _, ok := parser.SplitWindsurfVirtualPath(
		parser.VirtualSourcePath(path, filepath.Base(path)),
	)
	return ok
}

// Watch returns a stream of events for the given session,
// emitting "session_updated" whenever the session's DB state
// changes and periodic "heartbeat" events so callers can detect
// a live channel. The returned channel is closed when ctx is
// cancelled. Returns an error if the session does not exist so a
// typo fails fast instead of producing an indefinite heartbeat
// stream.
func (b *directBackend) Watch(
	ctx context.Context, id string,
) (<-chan Event, error) {
	s, err := b.db.GetSession(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("watch: looking up session %q: %w", id, err)
	}
	if s == nil {
		return nil, fmt.Errorf("watch: session not found: %s", id)
	}
	w := sessionwatch.New(b.db, b.engine)
	ticks := w.Events(ctx, id)
	out := make(chan Event)
	go func() {
		defer close(out)
		heartbeat := time.NewTicker(
			sessionwatch.PollInterval * sessionwatch.HeartbeatTicks,
		)
		defer heartbeat.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-ticks:
				if !ok {
					return
				}
				if identity, ok := b.db.(db.SessionWatchStateStore); ok {
					state, e := identity.GetSessionWatchState(id)
					if e != nil {
						return
					}
					payload, e := json.Marshal(state)
					if e != nil {
						return
					}
					select {
					case out <- Event{Event: "session.identity", Data: string(payload)}:
					case <-ctx.Done():
						return
					}
					if state.State != db.SessionWatchResolved {
						return
					}
				}
				select {
				case out <- Event{Event: "session_updated", Data: id}:
				case <-ctx.Done():
					return
				}
			case <-heartbeat.C:
				select {
				case out <- Event{Event: "heartbeat", Data: time.Now().UTC().Format(time.RFC3339)}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

// Search runs a full-text session search, mirroring the logic in
// internal/server.humaSearch so both transports return identical
// results: the raw query is normalized via db.PrepareFTSQuery, the
// limit is clamped to [1, searchdb.MaxSearchLimit] (defaulting to
// searchdb.DefaultSearchLimit), and a store without an FTS index yields
// ErrSearchUnavailable rather than an opaque failure.
func (b *directBackend) Search(
	ctx context.Context, req SearchRequest,
) (*SessionSearchResult, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, &db.SearchInputError{Msg: "search: query required"}
	}
	for _, d := range []string{req.DateFrom, req.DateTo} {
		if d != "" && !timeutil.IsValidDate(d) {
			return nil, &db.SearchInputError{Msg: "search: invalid date format: use YYYY-MM-DD"}
		}
	}
	if req.DateFrom != "" && req.DateTo != "" && req.DateFrom > req.DateTo {
		return nil, &db.SearchInputError{Msg: "search: date_from must not be after date_to"}
	}
	timezone, err := db.NormalizeSessionTimezone(req.Timezone)
	if err != nil {
		return nil, &db.SearchInputError{Msg: "search: " + err.Error()}
	}
	project, err := projectKeyFilter(ctx, b.db, req.Project, req.ProjectKey)
	if err != nil {
		return nil, err
	}
	if !b.db.HasFTS(ctx) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if b.local == nil {
			return nil, ErrSearchUnavailable
		}
		return nil, b.local.FTSUnavailableError(ErrSearchUnavailable)
	}
	// Match the HTTP handler's clampLimit semantics: <=0 -> default,
	// over-max -> max. (db.Search would otherwise snap an over-max
	// value to the default; pre-clamping keeps parity with the REST
	// path, which clamps before calling the store.)
	limit := req.Limit
	if limit <= 0 {
		limit = searchdb.DefaultSearchLimit
	} else if limit > searchdb.MaxSearchLimit {
		limit = searchdb.MaxSearchLimit
	}
	page, err := b.db.Search(ctx, db.SearchFilter{
		DateFrom: req.DateFrom,
		DateTo:   req.DateTo,
		Timezone: timezone,
		// Pass the query through untouched. db.Search prepares it itself,
		// and pre-quoting here made every Chinese query look like an
		// explicit FTS5 expression, which skipped word segmentation.
		Query:   query,
		Project: project,
		Sort:    req.Sort,
		Cursor:  req.Cursor,
		Limit:   limit,
	})
	if err != nil {
		return nil, err
	}
	// The store may keep this page for other callers.
	results := append([]searchdb.SearchResult{}, page.Results...)
	for i := range results {
		results[i].Name = secrets.Redact(results[i].Name)
		results[i].Snippet = maskSnippet(results[i].Snippet)
	}
	return &SessionSearchResult{
		Results:    results,
		NextCursor: page.NextCursor,
	}, nil
}

var snippetTag = regexp.MustCompile(`</?mark>`)

// maskSnippet masks detected secrets in a search snippet and keeps its
// highlights, unless one stands inside a secret.
func maskSnippet(snippet string) string {
	return secrets.RedactTagged(snippet, snippetTag.FindAllStringIndex(snippet, -1))
}

// UsageSummary validates the request, runs the daily-usage query
// through the store, and folds the per-day breakdowns into range-wide
// totals. It works over SQLite and the PG read store because
// db.GetDailyUsage is on archivedb.Store; a read store that cannot serve usage
// returns db.ErrReadOnly, which callers surface as 501.
func (b *directBackend) UsageSummary(
	ctx context.Context, req UsageRequest,
) (*UsageSummaryResult, error) {
	var err error
	req.Machine, err = db.ResolveMachineFilter(ctx, b.db, req.Machine)
	if err != nil {
		return nil, err
	}
	req, err = ResolveUsageProjectKeys(ctx, b.db, req)
	if err != nil {
		return nil, err
	}
	f, err := BuildUsageFilter(req, b.modelGroups)
	if err != nil {
		return nil, err
	}
	planFilter := f
	if req.GroupModels {
		planFilter.ModelAliases = b.modelGroups.Aliases()
	}
	// Both aggregates read the same filter and neither needs the other.
	var result usagedb.DailyUsageResult
	var planUsage usagedb.PlanUsageSessionCounts
	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() error {
		var readErr error
		result, readErr = b.db.GetDailyUsage(groupCtx, f)
		return readErr
	})
	group.Go(func() error {
		var readErr error
		planUsage, readErr = b.db.GetPlanUsageSessionCounts(groupCtx, planFilter)
		return readErr
	})
	if err := group.Wait(); err != nil {
		return nil, err
	}
	if req.GroupModels && b.modelGroups.Configured() {
		if err := b.modelGroups.GroupDaily(result.Daily); err != nil {
			return nil, err
		}
		result.SchemaVersion = 0
		result.Pricing = nil
	}
	summary, err := buildUsageSummary(f, result, planUsage)
	if err != nil {
		return nil, err
	}
	if req.GroupModels {
		summary.ModelAliases = b.modelGroups.Aliases()
	}
	if !result.CatchingUp &&
		parser.AgentFilterLacksPerMessageTokenData(f.Agent) &&
		usagedb.NoTokenData(result.Totals) {
		matchingSessions, err := b.db.GetUsageMatchingSessionCount(ctx, f)
		if err != nil {
			return nil, err
		}
		if matchingSessions > 0 {
			summary.UnsupportedUsage = &UnsupportedUsage{
				Kind: UnsupportedUsageKindForAgentFilter(f.Agent),
			}
		}
	}
	return summary, nil
}

// UsageHourly validates the request, runs the hourly-usage query through the
// store, and folds per-hour agent breakdowns into range-wide agent totals.
func (b *directBackend) UsageHourly(
	ctx context.Context, req UsageRequest,
) (*UsageHourlyResult, error) {
	var err error
	req.Machine, err = db.ResolveMachineFilter(ctx, b.db, req.Machine)
	if err != nil {
		return nil, err
	}
	req, err = ResolveUsageProjectKeys(ctx, b.db, req)
	if err != nil {
		return nil, err
	}
	f, err := BuildHourlyUsageFilter(req, b.modelGroups)
	if err != nil {
		return nil, err
	}
	result, err := b.db.GetHourlyUsage(ctx, f)
	if err != nil {
		return nil, err
	}
	return buildUsageHourly(f, result)
}

// SessionUsage reads one session's usage through LoadSessionUsage, the
// path `session usage` uses for direct and PostgreSQL reads.
func (b *directBackend) SessionUsage(
	ctx context.Context, req SessionUsageRequest,
) (*SessionUsageReport, error) {
	return LoadSessionUsage(ctx, b.db, req)
}

func (b *directBackend) UsagePairwiseComparison(
	ctx context.Context, req UsagePairwiseComparisonRequest,
) (*UsagePairwiseComparisonResponse, error) {
	ctx = usagedb.WithUsageWindowMemo(ctx)
	var err error
	req.Machine, err = db.ResolveMachineFilter(ctx, b.db, req.Machine)
	if err != nil {
		return nil, err
	}
	req.UsageRequest, err = ResolveUsageProjectKeys(ctx, b.db, req.UsageRequest)
	if err != nil {
		return nil, err
	}
	base, err := BuildUsageFilter(req.UsageRequest, b.modelGroups)
	if err != nil {
		return nil, err
	}
	useDefault := req.LeftDimension == "" && req.LeftValue == "" && req.RightDimension == "" && req.RightValue == ""
	var rankingResult usagedb.DailyUsageResult
	if req.FallbackToDefault && !useDefault {
		if err := validatePairwiseDimension(req.LeftDimension, req.LeftValue, "left"); err != nil {
			return nil, err
		}
		if err := validatePairwiseDimension(req.RightDimension, req.RightValue, "right"); err != nil {
			return nil, err
		}
	}
	if useDefault || req.FallbackToDefault {
		left, right := req.LeftValue, req.RightValue
		if req.LeftDimension == "model" {
			left = b.modelGroups.Expand(left)
		}
		if req.RightDimension == "model" {
			right = b.modelGroups.Expand(right)
		}
		rankingFilter := base
		rankingFilter.Breakdowns, rankingFilter.PairwiseSides = true, true
		rankingFilter.SkipSessionCounts = true
		rankingResult, err = b.db.GetDailyUsage(ctx, rankingFilter)
		if err != nil {
			return nil, err
		}
		rankingPlanUsage, err := b.db.GetPlanUsageSessionCounts(ctx, rankingFilter)
		if err != nil {
			return nil, err
		}
		summary, err := buildUsageSummary(rankingFilter, rankingResult, rankingPlanUsage)
		if err != nil {
			return nil, err
		}
		useDefault = useDefault || !usagePairwiseSideInRanking(summary, req.LeftDimension, left, b.modelGroups.Configured()) || !usagePairwiseSideInRanking(summary, req.RightDimension, right, b.modelGroups.Configured())
		if useDefault {
			if req.GroupModels && b.modelGroups.Configured() {
				if err := b.modelGroups.GroupDaily(rankingResult.Daily); err != nil {
					return nil, err
				}
				summary.ModelTotals, err = foldModelTotals(rankingResult.Daily, nil)
				if err != nil {
					return nil, err
				}
			}
			req.LeftDimension, req.LeftValue, req.RightDimension, req.RightValue = defaultUsagePairwiseSelection(summary)
		}
		if req.LeftDimension == "" {
			out, err := BuildUsagePairwiseComparisonResult(usagedb.DailyUsageResult{}, usagedb.DailyUsageResult{})
			return &out, err
		}
	}
	req.LeftProjectLabels, err = resolvePairwiseProjectLabels(ctx, b.db, req.LeftDimension, req.LeftValue)
	if err != nil {
		return nil, err
	}
	req.RightProjectLabels, err = resolvePairwiseProjectLabels(ctx, b.db, req.RightDimension, req.RightValue)
	if err != nil {
		return nil, err
	}
	query := req
	if query.LeftDimension == "model" {
		query.LeftValue = b.modelGroups.Expand(query.LeftValue)
	}
	if query.RightDimension == "model" {
		query.RightValue = b.modelGroups.Expand(query.RightValue)
	}
	leftFilter, leftEmpty, rightFilter, rightEmpty, err := buildUsagePairwiseFilters(query, base)
	if err != nil {
		return nil, err
	}
	leftFilter.Breakdowns = false
	rightFilter.Breakdowns = false
	leftFilter.BranchBreakdowns = false
	rightFilter.BranchBreakdowns = false
	leftFilter.SkipSessionCounts = false
	rightFilter.SkipSessionCounts = false

	var leftResult usagedb.DailyUsageResult
	var rightResult usagedb.DailyUsageResult
	readSide := func(ctx context.Context, dimension string, filter usagedb.UsageFilter) (usagedb.DailyUsageResult, error) {
		values := splitCSVTokens(filter.Model)
		if dimension == "project" {
			values = filter.ProjectFilterLabels()
		}
		if result, ok := rankingResult.Pairwise.Side(dimension, values); ok && !usagePairwiseSideUnpriced(rankingResult, dimension, values) && result.Totals.TotalCost.Microdollars != 0 {
			return result, nil
		}
		return b.db.GetDailyUsage(ctx, filter)
	}
	group, groupCtx := errgroup.WithContext(ctx)
	if !leftEmpty {
		group.Go(func() error {
			var readErr error
			leftResult, readErr = readSide(groupCtx, req.LeftDimension, leftFilter)
			return readErr
		})
	}
	if !rightEmpty {
		group.Go(func() error {
			var readErr error
			rightResult, readErr = readSide(groupCtx, req.RightDimension, rightFilter)
			return readErr
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}

	out, err := BuildUsagePairwiseComparisonResult(leftResult, rightResult)
	if err != nil {
		return nil, err
	}
	out.Left.Dimension, out.Left.Value = req.LeftDimension, req.LeftValue
	out.Right.Dimension, out.Right.Value = req.RightDimension, req.RightValue
	return &out, nil
}

// usagePairwiseSideUnpriced reports whether a selected project has unpriced
// usage. Ranked sides already mark unpriced models inexact.
func usagePairwiseSideUnpriced(ranking usagedb.DailyUsageResult, dimension string, values []string) bool {
	return dimension == "project" && slices.ContainsFunc(ranking.Daily, func(day usagedb.DailyUsageEntry) bool {
		return slices.ContainsFunc(day.ProjectBreakdowns, func(p usagedb.ProjectBreakdown) bool {
			return p.Unpriced && slices.ContainsFunc(values, func(v string) bool { return export.SafeProjectDisplayLabel(v) == p.Project })
		})
	})
}

// maxContentSearchContext is the largest --context value SearchContent
// accepts. Larger requests are rejected rather than silently clamped, so a
// caller who asks for more context than the store will give is told, rather
// than getting a page that quietly carries less than requested.
const maxContentSearchContext = 10

func keywordFallbackReason(err error) (string, bool) {
	switch unavailable, ok := errors.AsType[*db.SemanticUnavailableError](err); {
	case ok:
		return unavailable.Reason, true
	case errors.Is(err, db.ErrSemanticUnavailable):
		return "not set up", true
	case errors.Is(err, db.ErrSemanticTransient):
		log.Printf("search by meaning: %v", err)
		return db.SemanticTransientReason, true
	}
	return "", false
}

// SearchContent maps the transport-neutral request to a
// db.ContentSearchFilter, calls the store, and redacts secret-shaped
// spans from each snippet unless Reveal is set. When Context > 0, each
// match is additionally enriched with ContextBefore/ContextAfter (see
// enrichContentContext).
func (b *directBackend) SearchContent(
	ctx context.Context, req ContentSearchRequest,
) (*ContentSearchResult, error) {
	req, err := NormalizeContentSearchRequest(req)
	if err != nil {
		return nil, err
	}
	ctx, cancel := ContentSearchContext(ctx, b, req)
	defer cancel()
	var excludeActiveSince time.Time
	if req.ExcludeActiveSince != "" {
		excludeActiveSince, err = time.Parse(time.RFC3339, req.ExcludeActiveSince)
		if err != nil || excludeActiveSince.IsZero() {
			return nil, &db.SearchInputError{Msg: "search: invalid exclude_active_since: use RFC3339"}
		}
	}
	if req.Mode == "fts" || req.Mode == "terms" {
		for _, s := range req.Sources {
			if s != "messages" {
				return nil, &db.SearchInputError{Msg: fmt.Sprintf(
					"search: %s searches messages only (got source %q)", req.Mode, s)}
			}
		}
		req.Sources = []string{"messages"}
	}
	// Context < 0 (reachable via `--context -5` or a direct SessionService
	// caller) is treated as "off" rather than rejected; only exceeding the
	// max is a hard error.
	if req.Context < 0 {
		req.Context = 0
	}
	if req.Context > maxContentSearchContext {
		return nil, &db.SearchInputError{Msg: "context: maximum is 10"}
	}
	timezone, err := db.NormalizeSessionTimezone(req.Timezone)
	if err != nil {
		return nil, &db.SearchInputError{Msg: "search: " + err.Error()}
	}
	req.Timezone = timezone
	req.Machine, err = db.ResolveMachineFilter(ctx, b.db, req.Machine)
	if err != nil {
		return nil, err
	}
	req.Project, err = projectKeyFilter(ctx, b.db, req.Project, req.ProjectKey)
	if err != nil {
		return nil, err
	}
	req.ProjectKey = ""
	filter := db.ContentSearchFilter{
		Pattern:            req.Pattern,
		Mode:               req.Mode,
		Sources:            req.Sources,
		ExcludeSystem:      req.ExcludeSystem,
		FailedOnly:         req.FailedOnly,
		Tool:               req.Tool,
		Operation:          req.Operation,
		Project:            req.Project,
		ExcludeProject:     req.ExcludeProject,
		Machine:            req.Machine,
		GitBranch:          req.GitBranch,
		SessionID:          req.SessionID,
		GitBranchExact:     req.GitBranchExact,
		Agent:              req.Agent,
		Date:               req.Date,
		DateFrom:           req.DateFrom,
		DateTo:             req.DateTo,
		Timezone:           req.Timezone,
		ActiveSince:        req.ActiveSince,
		ExcludeActiveSince: excludeActiveSince,
		IncludeChildren:    req.IncludeChildren,
		IncludeAutomated:   req.IncludeAutomated,
		IncludeOneShot:     req.IncludeOneShot,
		ExcludeSessionIDs:  req.ExcludeSessionIDs,
		Scope:              req.Scope,
		// The store builds snippets from the full source field and redacts
		// secrets (including ones straddling the snippet window) unless reveal
		// is set. Redacting the pre-truncated snippet here would miss those.
		RevealSecrets: req.Reveal,
		Limit:         req.Limit,
		Cursor:        req.Cursor,
	}
	if req.Mode == "fts" || req.Mode == "hybrid" {
		filter.Pattern = db.StraightSearchQuotes(req.Pattern)
	}
	var page db.ContentSearchPage
	candidateTruncated := false
	if len(req.Concepts) > 0 && (req.FailedOnly || req.Tool != "" || req.Operation != "") {
		return nil, &db.SearchInputError{Msg: "search: failed, tool, and operation filters need substring, regex, or literal mode"}
	}
	if len(req.Concepts) > 0 {
		page, candidateTruncated, err = b.searchContentConcepts(ctx, filter, req.Concepts)
	} else {
		page, err = b.db.SearchContent(ctx, filter)
	}
	var effectiveMode, note string
	if reason, ok := keywordFallbackReason(err); ok && req.Mode == "hybrid" && req.KeywordFallback {
		filter.KeywordOnly, effectiveMode, note = true, "hybrid_keyword", "Search by meaning is unavailable: "+reason+". Returned hybrid keyword matches only."
		if named, ok := b.db.(db.MemoryBackendNamer); !ok || named.MemoryBackendName() == "cockroach" {
			note += " Query words must appear. If matches are empty or few, try short substring queries with key terms or synonyms."
		}
		if reason == "not set up" {
			note += " To enable search by meaning, run `agentsview index embeddings build` or turn it on in Settings → Embeddings → Turn on."
		}
		page, err = b.db.SearchContent(ctx, filter)
	}
	if err != nil {
		return nil, err
	}
	for i := range page.Matches {
		if name := page.Matches[i].DisplayName; name != nil && !req.Reveal {
			page.Matches[i].DisplayName = new(secrets.Redact(*name))
		}
	}
	ctx, cancelFollowup := ContentSearchFollowupContext(ctx, b, req)
	defer cancelFollowup()
	revisionBound := true
	for i := range page.Matches {
		if !matchRevisionBound(page.Matches[i]) {
			revisionBound = false
			break
		}
	}
	if req.Context > 0 {
		contextBound, err := b.enrichContentContext(
			ctx, page.Matches, req.Context, req.Reveal, req.ExcludeSystem,
		)
		if err != nil {
			return nil, err
		}
		revisionBound = revisionBound && contextBound
	}
	status, statusErr := b.memoryStatusForSearch(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	coverage := status.Coverage()
	if statusErr != nil {
		unknown := MemoryCapabilityStatus{Status: MemoryUnknown, Reason: "status_probe_failed"}
		coverage = MemoryCoverage{
			Status: MemoryUnknown, Lexical: unknown,
			Semantic: MemoryVectorStatus{Status: unknown.Status, Reason: unknown.Reason},
		}
	}
	return &ContentSearchResult{
		ActiveFilterApplied: !excludeActiveSince.IsZero(),
		Matches:             page.Matches,
		NextCursor:          page.NextCursor,
		RevisionBound:       revisionBound,
		Coverage:            coverage,
		EffectiveMode:       effectiveMode,
		Note:                note,
		CandidateTruncated:  candidateTruncated,
	}, nil
}

// contentContextConcurrency bounds the context-window reads one content
// search page starts at once on a networked store.
const contentContextConcurrency = 8

// readsOverlap reports whether independent reads on store should run at
// the same time. Each read on a networked store such as PostgreSQL waits on
// a round trip, so overlapping them saves that wait. The local SQLite
// archive answers in-process, and its small concurrent reads are slower
// than the same reads in order: on a 12,600-session archive, 50 context
// windows took 11 ms in order and 19 ms four at a time.
func readsOverlap(store archivedb.Store) bool {
	_, local := store.(*archivedb.DB)
	return !local
}

// enrichContentContext populates ContextBefore/ContextAfter on each match
// with a non-negative Ordinal, fetching n messages of context on each side
// of the match's ordinal and splitting the returned (ascending, anchor
// included) window on the anchor -- the anchor row is dropped from both
// slices since it duplicates the match already in the page. Matches with a
// negative ordinal are left unenriched: no current search path produces
// one, but a defensive skip here means a future one (e.g. a name-only
// match with no message row) degrades gracefully instead of panicking on
// the *w.Around dereference or fetching the wrong window.
//
// Unlike the match's own Snippet, context messages are full db.Message
// values pulled straight from GetMessagesWindow with no redaction applied
// by the store -- they were never part of the search hit, so
// ContentSearchFilter.RevealSecrets (which only governs snippet redaction)
// never touches them. When reveal is false, every context message is
// redacted here via RedactMessageSecrets before being attached to the
// match, so context_before/context_after never leak a secret from an
// adjacent message regardless of transport (HTTP, CLI, MCP all share this
// path). When reveal is true the raw messages are attached unchanged, same
// as the snippet path.
//
// The context window is read at whatever transcript revision the store
// holds when the read runs, which can be newer than the revision the match
// cites when a sync lands between the search and the context read. Each
// window reports its revision; the returned bool is false when any window
// came from a different revision than its match, so the caller can drop
// the revision-bound claim instead of advertising context from a
// transcript version the citation does not describe.
func (b *directBackend) enrichContentContext(
	ctx context.Context, matches []db.ContentMatch, n int, reveal, excludeSystem bool,
) (bool, error) {
	// Each match reads its own window, so on a networked store the reads
	// run concurrently. Every goroutine writes only its own match and its
	// own stale flag.
	stale := make([]bool, len(matches))
	group, groupCtx := errgroup.WithContext(ctx)
	if readsOverlap(b.db) {
		group.SetLimit(contentContextConcurrency)
	} else {
		group.SetLimit(1)
	}
	for i := range matches {
		m := &matches[i]
		if m.Ordinal < 0 {
			continue
		}
		group.Go(func() error {
			anchor := m.Ordinal
			var revision string
			msgs, err := b.db.GetMessagesWindow(groupCtx, m.SessionID, db.MessageWindow{
				Around: &anchor, Before: n, After: n, ExcludeSystem: excludeSystem, ObservedRevision: &revision,
			})
			if err != nil {
				return fmt.Errorf("content search context: %w", err)
			}
			stale[i] = revision != m.TranscriptRevision
			for _, msg := range msgs {
				if msg.SourceSubtype == parser.SourceSubtypeWithdrawn {
					continue
				}
				if !reveal {
					msg = RedactMessageSecrets(msg)
				}
				switch {
				case msg.Ordinal < anchor:
					m.ContextBefore = append(m.ContextBefore, msg)
				case msg.Ordinal > anchor:
					m.ContextAfter = append(m.ContextAfter, msg)
				}
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return false, err
	}
	return !slices.Contains(stale, true), nil
}

// RedactMessageSecrets returns a copy of m with every secret-shaped span
// masked in its user-visible text fields: message content, thinking text,
// and each tool call's input/output payloads (InputJSON, ResultContent, and
// every ResultEvent's Content). It mirrors the masking the search-snippet
// path already applies via secrets.RedactWindow, but a context message has
// no known match offset to window around, so the whole-string secrets.Redact
// scan is used instead. Tool payloads go through secrets.RedactJSON, which
// scans decoded strings so JSON escapes cannot hide a secret. Session HTML
// and Markdown exports use it too. m.ToolResults is not touched: it is a transient
// parse-time field (json:"-") that GetMessagesWindow never populates, so it
// never reaches a transport response.
func RedactMessageSecrets(m db.Message) db.Message {
	m.Content = secrets.Redact(m.Content)
	m.ThinkingText = secrets.Redact(m.ThinkingText)
	if len(m.ToolCalls) == 0 {
		return m
	}
	toolCalls := make([]db.ToolCall, len(m.ToolCalls))
	for i, tc := range m.ToolCalls {
		tc.InputJSON = secrets.RedactJSON(tc.InputJSON)
		tc.ResultContent = secrets.RedactJSON(tc.ResultContent)
		if len(tc.ResultEvents) > 0 {
			events := make([]db.ToolResultEvent, len(tc.ResultEvents))
			for j, ev := range tc.ResultEvents {
				ev.Content = secrets.RedactJSON(ev.Content)
				events[j] = ev
			}
			tc.ResultEvents = events
		}
		toolCalls[i] = tc
	}
	m.ToolCalls = toolCalls
	return m
}

func (b *directBackend) ListRecallEntries(
	ctx context.Context, f RecallFilter,
) (*RecallList, error) {
	if err := ValidateRecallEntryLimit(f.Limit); err != nil {
		return nil, err
	}
	query := recallFilterToDB(f)
	if err := recalldb.ValidateRecallQuery(query); err != nil {
		return nil, err
	}
	query = recalldb.NormalizeRecallQuery(query)
	if err := ValidateRecallListQuery(query); err != nil {
		return nil, err
	}
	if strings.TrimSpace(f.Query) == "" {
		var cursor *RecallListCursor
		if f.Cursor != "" {
			decoded, err := DecodeRecallListCursor(f.Cursor)
			if err != nil {
				return nil, recalldb.ErrInvalidRecallQuery
			}
			filterHash, err := RecallListFilterHash(query)
			if err != nil {
				return nil, err
			}
			if decoded.FilterHash != filterHash {
				return nil, recalldb.ErrInvalidRecallQuery
			}
			cursor = &decoded
		}
		entries, next, err := ListRecentRecallEntriesPage(ctx, b.db, query, cursor)
		if err != nil {
			return nil, err
		}
		return &RecallList{RecallEntries: entries, TrustedOnly: f.TrustedOnly, NextCursor: next}, nil
	}
	if f.Cursor != "" {
		return nil, recalldb.ErrInvalidRecallQuery
	}
	page, err := b.db.QueryRecallEntries(ctx, query)
	if err != nil {
		return nil, err
	}
	if page.RecallEntries == nil {
		page.RecallEntries = []recalldb.RecallResult{}
	}
	return &RecallList{
		RecallEntries: page.RecallEntries,
		TrustedOnly:   f.TrustedOnly,
	}, nil
}

func (b *directBackend) GetRecallEntry(
	ctx context.Context, id string,
) (*recalldb.RecallEntry, error) {
	return b.db.GetRecallEntry(ctx, id)
}

func (b *directBackend) QueryRecallEntries(
	ctx context.Context, req RecallQuery,
) (*RecallQueryResult, error) {
	return QueryRecallStore(ctx, b.db, req)
}

func (b *directBackend) ImportRecallEntries(
	ctx context.Context, r io.Reader, opts recalldb.RecallImportOptions,
) (*recalldb.RecallImportResult, error) {
	if b.local == nil {
		return nil, db.ErrReadOnly
	}
	result, err := b.local.ImportAcceptedRecallEntriesJSONLWithOptions(
		ctx, r, opts,
	)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func recallFilterToDB(f RecallFilter) recalldb.RecallQuery {
	return recalldb.RecallQuery{
		Text:                f.Query,
		UpdatedSince:        f.UpdatedSince,
		CreatedSince:        f.CreatedSince,
		Project:             f.Project,
		CWD:                 f.CWD,
		GitBranch:           f.GitBranch,
		Agent:               f.Agent,
		Type:                f.Type,
		Scope:               f.Scope,
		Status:              f.Status,
		ExtractorMethod:     f.ExtractorMethod,
		SourceSessionID:     f.SourceSessionID,
		SourceEpisodeID:     f.SourceEpisodeID,
		SourceRunID:         f.SourceRunID,
		SupersedesEntryID:   f.SupersedesEntryID,
		SupersededByEntryID: f.SupersededByEntryID,
		TrustedOnly:         f.TrustedOnly,
		Limit:               f.Limit,
	}
}

const secretSourceChanged = "source changed; cannot reveal"

func (b *directBackend) ListSecrets(
	ctx context.Context, f SecretListFilter,
) (*SecretFindingList, error) {
	// Unspecified confidence shows definite findings only. Candidates
	// (e.g. high-entropy assignments) are FP-prone investigative material
	// and must be opted into explicitly with confidence "candidate" or
	// "all". This matches the product meaning of has_secret and
	// secret_leak_count, which count definite findings only.
	confidence := f.Confidence
	if confidence == "" {
		confidence = secrets.ConfidenceDefinite
	}
	page, err := b.db.ListSecretFindings(ctx, annotationdb.SecretFindingFilter{
		Project: f.Project, Agent: f.Agent,
		DateFrom: f.DateFrom, DateTo: f.DateTo,
		Rule: f.Rule, Confidence: confidence,
		RulesVersions: secrets.ActiveRulesVersions(),
		Limit:         f.Limit, Cursor: f.Cursor,
	})
	if err != nil {
		return nil, err
	}
	if f.Reveal {
		for i := range page.Findings {
			page.Findings[i].RedactedMatch = b.revealFinding(ctx, page.Findings[i])
		}
	}
	return &SecretFindingList{
		Findings: page.Findings, NextCursor: page.NextCursor,
	}, nil
}

func (b *directBackend) ScanSecrets(
	ctx context.Context, in SecretScanInput,
	progress func(SecretScanProgress),
) (*SecretScanSummary, error) {
	if b.engine == nil {
		return nil, db.ErrReadOnly
	}
	sum, err := b.engine.ScanSecrets(ctx, sync.SecretScanInput{
		Backfill: in.Backfill, Project: in.Project, Agent: in.Agent,
		DateFrom: in.DateFrom, DateTo: in.DateTo,
	}, func(p sync.SecretScanProgress) {
		if progress != nil {
			progress(SecretScanProgress{Scanned: p.Scanned, Total: p.Total})
		}
	})
	// The engine commits per-session results as it walks and reports
	// what landed before a failure or cancellation; the partial summary
	// travels with the error so callers can tell whether eligibility
	// already changed.
	summary := &SecretScanSummary{
		Scanned:           sum.Scanned,
		WithSecrets:       sum.WithSecrets,
		TotalFindings:     sum.TotalFindings,
		DefiniteFindings:  sum.DefiniteFindings,
		CandidateFindings: sum.CandidateFindings,
	}
	return summary, err
}

// revealFinding re-reads the finding's source by its stored coordinates and
// returns the full value only if the same rule still matches there; otherwise
// a marker. It never logs or stores the value.
func (b *directBackend) revealFinding(
	ctx context.Context, f annotationdb.SecretFindingRow,
) string {
	src, ok, err := b.db.SecretFindingSource(ctx, f.SecretFinding)
	if err != nil || !ok {
		return secretSourceChanged
	}
	value, ok := secrets.Verify(
		f.RuleName, f.LocationKind, src, f.MatchStart, f.MatchEnd,
	)
	if !ok {
		return secretSourceChanged
	}
	return value
}

// Stats delegates to db.GetSessionStats on the underlying *archivedb.DB.
// Requires a local *archivedb.DB (not a generic archivedb.Store) because the v1
// stats computation reaches into SQLite-specific helpers; read-only
// backends constructed via NewReadOnlyBackend return db.ErrReadOnly.
func (b *directBackend) Stats(
	ctx context.Context, f StatsFilter,
) (*SessionStats, error) {
	if b.local == nil {
		return nil, db.ErrReadOnly
	}
	f.Agent = normalizeStatsAgentFilter(f.Agent)
	stats, err := b.local.GetSessionStats(ctx, analyticsdb.StatsFilter{
		Since:                  f.Since,
		Until:                  f.Until,
		Agent:                  f.Agent,
		ApplyDefaultVisibility: f.ApplyDefaultVisibility,
		IncludeOneShot:         f.IncludeOneShot,
		IncludeAutomated:       f.IncludeAutomated,
		IncludeProjects:        f.IncludeProjects,
		ExcludeProjects:        f.ExcludeProjects,
		Timezone:               f.Timezone,
		OutcomesOnly:           f.OutcomesOnly,
		IncludeGitOutcomes:     f.IncludeGitOutcomes,
		IncludeGitHubOutcomes:  f.IncludeGitHubOutcomes,
		GHToken:                f.GHToken,
	})
	if err != nil {
		return nil, err
	}
	if f.OutcomesOnly {
		return stats, nil
	}
	archiveOnly, err := b.local.IsArchiveOnly(ctx)
	if err != nil {
		return nil, err
	}
	stats.CodeAttribution = collectCodeAttribution(ctx, f, stats, archiveOnly)
	return stats, nil
}

func collectCodeAttribution(ctx context.Context,
	f StatsFilter,
	stats *SessionStats,
	archiveOnly bool,
) *analyticsdb.CodeAttribution {
	if stats == nil {
		return nil
	}
	sources := []analyticsdb.CodeAttributionSource{}
	if archiveOnly {
		for _, outcome := range []struct {
			provider  string
			requested bool
		}{
			{"git", f.IncludeGitOutcomes}, {"github", f.IncludeGitHubOutcomes},
		} {
			if outcome.requested {
				sources = append(sources, analyticsdb.CodeAttributionSource{
					Provider: outcome.provider, Scope: "machine_local", Status: "unavailable",
					Warnings: []string{outcome.provider + " outcomes are unavailable in an archive-only database"},
				})
			}
		}
	}
	if source, ok := collectCursorAttribution(ctx, f, stats, archiveOnly); ok {
		sources = append(sources, source)
	}
	if len(sources) == 0 {
		return nil
	}
	slices.SortFunc(sources, func(a, b analyticsdb.CodeAttributionSource) int {
		if n := strings.Compare(a.Provider, b.Provider); n != 0 {
			return n
		}
		if n := strings.Compare(a.Scope, b.Scope); n != 0 {
			return n
		}
		return strings.Compare(a.Status, b.Status)
	})
	return &analyticsdb.CodeAttribution{Sources: sources}
}

func collectCursorAttribution(ctx context.Context,
	f StatsFilter,
	stats *SessionStats,
	archiveOnly bool,
) (analyticsdb.CodeAttributionSource, bool) {
	decision := cursorAttributionDecision(f)
	if archiveOnly && decision != cursorAttributionSkip {
		return cursorAttributionSource("unavailable", "Cursor attribution is unavailable in an archive-only database"), true
	}
	switch decision {
	case cursorAttributionSkip:
		return analyticsdb.CodeAttributionSource{}, false
	case cursorAttributionUnsupportedProjectFilter:
		return cursorAttributionSource(
			"unsupported_filter",
			"Cursor attribution is machine-local and cannot be scoped by project filters",
		), true
	case cursorAttributionLoad:
		// Load attribution for the supported window below.
	}
	from, err := time.Parse(time.RFC3339, stats.Window.Since)
	if err != nil {
		return cursorAttributionSource(
			"error",
			"failed to parse stats window for Cursor attribution",
		), true
	}
	to, err := time.Parse(time.RFC3339, stats.Window.Until)
	if err != nil {
		return cursorAttributionSource(
			"error",
			"failed to parse stats window for Cursor attribution",
		), true
	}
	attr, status, err := cursor.LoadCursorAttribution(ctx, from, to)
	if err != nil {
		return cursorAttributionSource(
			"error",
			"failed to load Cursor attribution: "+err.Error(),
		), true
	}
	return mapCursorAttributionSource(attr, status), true
}

func normalizeStatsAgentFilter(raw string) string {
	parts := strings.Split(raw, ",")
	filtered := parts[:0]
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || part == "all" {
			continue
		}
		filtered = append(filtered, part)
	}
	return strings.Join(filtered, ",")
}

type cursorAttributionLoadDecision int

const (
	cursorAttributionLoad cursorAttributionLoadDecision = iota
	cursorAttributionSkip
	cursorAttributionUnsupportedProjectFilter
	cursorAttributionScopeMachineLocal = "machine_local"
)

func cursorAttributionDecision(f StatsFilter) cursorAttributionLoadDecision {
	agents := strings.Split(normalizeStatsAgentFilter(f.Agent), ",")
	seen := 0
	hasCursor := false
	for _, agent := range agents {
		agent = strings.TrimSpace(agent)
		if agent == "" {
			continue
		}
		seen++
		if agent == "cursor" {
			hasCursor = true
		}
	}
	if seen > 0 && !hasCursor {
		return cursorAttributionSkip
	}
	if len(f.IncludeProjects) > 0 || len(f.ExcludeProjects) > 0 {
		return cursorAttributionUnsupportedProjectFilter
	}
	return cursorAttributionLoad
}

func mapCursorAttributionSource(
	attr *cursor.CursorAttribution,
	status cursor.CursorAttributionStatus,
) analyticsdb.CodeAttributionSource {
	if attr == nil {
		out := cursorAttributionSource(string(status), "")
		if status == cursor.CursorAttributionUnavailable {
			out.Warnings = []string{
				"Cursor attribution database is unavailable on this machine",
			}
		}
		return out
	}
	out := cursorAttributionSource(string(status), "")
	out.Metrics = &analyticsdb.CursorAttributionMetrics{
		ScoredCommits:        attr.ScoredCommits,
		LinesAdded:           attr.LinesAdded,
		LinesDeleted:         attr.LinesDeleted,
		TabLinesAdded:        attr.TabLinesAdded,
		TabLinesDeleted:      attr.TabLinesDeleted,
		ComposerLinesAdded:   attr.ComposerLinesAdded,
		ComposerLinesDeleted: attr.ComposerLinesDeleted,
		HumanLinesAdded:      attr.HumanLinesAdded,
		HumanLinesDeleted:    attr.HumanLinesDeleted,
		BlankLinesAdded:      attr.BlankLinesAdded,
		BlankLinesDeleted:    attr.BlankLinesDeleted,
		AIAuthoredPct:        attr.AIAuthoredPct,
	}
	if len(attr.ConversationCounts) == 0 {
		return out
	}
	out.Metrics.ConversationCounts = make(
		[]analyticsdb.CursorConversationCount,
		0,
		len(attr.ConversationCounts),
	)
	for _, entry := range attr.ConversationCounts {
		out.Metrics.ConversationCounts = append(
			out.Metrics.ConversationCounts,
			analyticsdb.CursorConversationCount{
				Model: entry.Model,
				Mode:  entry.Mode,
				Count: entry.Count,
			},
		)
	}
	return out
}

func cursorAttributionSource(status, warning string) analyticsdb.CodeAttributionSource {
	out := analyticsdb.CodeAttributionSource{
		Provider: "cursor",
		Status:   status,
		Scope:    cursorAttributionScopeMachineLocal,
	}
	if warning != "" {
		out.Warnings = []string{warning}
	}
	return out
}

func (b *directBackend) SessionCommits(ctx context.Context, id string) (*annotationdb.SessionCommitList, error) {
	reader, ok := b.db.(annotationdb.CommitLinkReader)
	if !ok {
		return nil, annotationdb.ErrCommitLinksUnavailable
	}
	return reader.SessionCommitLinks(ctx, id)
}

func (b *directBackend) CommitSessions(ctx context.Context, shas []string, origin string) (*annotationdb.CommitSessionList, error) {
	reader, ok := b.db.(annotationdb.CommitLinkReader)
	if !ok {
		return nil, annotationdb.ErrCommitLinksUnavailable
	}
	return reader.CommitSessionLinks(ctx, shas, origin)
}
