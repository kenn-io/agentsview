package exportdb

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"golang.org/x/sync/errgroup"
)

type reportingSourceLoadStats struct {
	ActivitySessions    int
	ActivityHistoryRows int
	UsageSessions       int
	PaddedUsageRows     int
	ReplySessions       int
}

type reportingExportSource struct {
	replies             reportingReplies
	localMachineID      string
	reportingMachineID  string
	machineAliases      map[string]string
	codexCloudAccounts  map[string]string
	codexCloudRepeats   reportingCodexCloudRepeats
	activitySessions    []reportingSourceSession
	activityEvents      []activity.ActivityEvent
	usageSessions       []activity.SessionMeta
	usageCandidates     []analyticsdb.ActivityReportUsageCandidate
	reportedUsage       map[time.Time][]activity.UsageRow
	standaloneUsage     []activity.UsageRow
	accountUsage        []reportingAccountRow
	cursorEvents        []reportingCursorEventRow
	cursorPolls         []reportingCursorPollRow
	pricing             []export.EffectivePricingRow
	pricingDigest       string
	rateMemo            *usagedb.UsageRateMemo
	createdAt           map[string]time.Time
	projectObservations []export.ProjectIdentityObservation
	archiveScope        export.IdentityScope
	references          map[string]export.ProjectReference
	localProjectKeys    map[string]string
	// startedInFolder holds the sessions whose saved start folder was
	// requested; nil when no folder was.
	startedInFolder map[string]bool

	loadStats reportingSourceLoadStats
	complete  []analyticsdb.ActivityReportUsageCandidate
	cloud     map[string]reportingCloudCopy
}

type reportingSourceSession struct {
	meta              activity.SessionMeta
	effectiveStart    string
	effectiveEnd      string
	terminalTimestamp string
}

type reportingDaySource struct {
	replies            reportingReplies
	archiveScope       export.IdentityScope
	localMachineID     string
	reportingMachineID string
	machineAliases     map[string]string
	archiveID          string
	activitySessions   []activity.SessionMeta
	activityIDs        []string
	activityEvents     []activity.ActivityEvent
	usageSessions      []activity.SessionMeta
	usageCandidates    []analyticsdb.ActivityReportUsageCandidate
	reportedUsage      []activity.UsageRow
	standaloneUsage    []activity.UsageRow
	accountUsage       []reportingAccountRow
	cursorEvents       []reportingCursorEventRow
	cursorPolls        []reportingCursorPollRow
	pricing            []export.EffectivePricingRow
	pricingDigest      string
	rateMemo           *usagedb.UsageRateMemo
	createdAt          map[string]time.Time
	projects           map[string]export.ProjectMapEntry
	references         map[string]export.ProjectReference
	localProjectKeys   map[string]string

	// codexCloudAccounts maps each Codex cloud session ID to the account
	// key it was fetched for, in schemas that report those sessions by
	// account. codexCloudRepeats holds the copies of chats the archive
	// holds more than once that no origin reports.
	codexCloudAccounts map[string]string
	codexCloudRepeats  reportingCodexCloudRepeats
	startedInFolder    map[string]bool
}

// reportingCodexCloudRepeats records how a Codex cloud chat that the
// archive holds more than once is reported. activity holds the copies whose
// activity no origin reports. usageOwner maps every copy of such a chat to
// the copy its usage reports under, or to empty when its usage is dropped.
type reportingCodexCloudRepeats struct {
	activity   map[string]bool
	usageOwner map[string]string
}

type reportingGroupOptions struct {
	size       int
	afterGroup func([]string)
}

type reportingWindow struct {
	start, end                 time.Time
	rangeStartUTC, rangeEndUTC string
	lowerBound, upperBound     string
	schemaVersion              int
	startFolders               []string
}

func (store *Export) loadReportingExportSource(ctx context.Context, start, end time.Time, schemaVersion int, byMachine bool, projectKeys, startFolders []string, groups reportingGroupOptions, afterSnapshot func(), afterSourceLoad func(reportingSourceLoadStats)) (reportingExportSource, error) {
	source := reportingExportSource{}
	if !start.Before(end) {
		if byMachine {
			tx, err := store.BeginReadTx(ctx)
			if err != nil {
				return source, err
			}
			defer tx.Rollback()
			if err := loadReportingMachineIdentity(ctx, tx, schemaVersion, store.ReportingMachine, &source); err != nil {
				return source, err
			}
		}
		if afterSourceLoad != nil {
			afterSourceLoad(source.observerStats())
		}
		return source, nil
	}
	query, err := activity.ResolveQuery(activity.QueryInput{
		Preset:   "custom",
		From:     start.Format(time.RFC3339),
		To:       end.Format(time.RFC3339),
		Timezone: "UTC",
	}, end)
	if err != nil {
		return source, fmt.Errorf("resolve reporting source range: %w", err)
	}
	rangeStartUTC, rangeEndUTC := analyticsdb.ActivityReportRangeBoundsUTC(query)

	w := reportingWindow{
		start: start, end: end,
		rangeStartUTC: rangeStartUTC, rangeEndUTC: rangeEndUTC,
		lowerBound:    usagedb.PaddedUTCBound(start.UTC().Format(time.RFC3339), -14),
		upperBound:    usagedb.PaddedUTCBound(end.UTC().Format(time.RFC3339), 14),
		schemaVersion: schemaVersion, startFolders: startFolders,
	}
	ids, err := store.ReportingSessionCandidates(ctx, rangeStartUTC, rangeEndUTC)
	if err != nil {
		return source, err
	}
	if err := store.addReportingUsageSessions(ctx, ids, w.lowerBound, w.upperBound); err != nil {
		return source, err
	}

	pricingTx, err := store.BeginReadTx(ctx)
	if err != nil {
		return source, err
	}
	defer pricingTx.Rollback()
	source.archiveScope, err = db.LoadExportArchiveScope(ctx, pricingTx)
	if err != nil {
		return source, err
	}
	source.pricing, source.pricingDigest, err = store.LoadExportPricingSnapshot(ctx, pricingTx, "")
	if err != nil {
		return source, err
	}
	if err := pricingTx.Commit(); err != nil {
		return source, err
	}
	source.rateMemo = usagedb.NewUsageRateMemo(export.NewPricingResolverWithDigest(source.pricing, source.pricingDigest))

	// Workers own disjoint chunks. Merge in ID order regardless of which finishes first.
	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(db.ReadAheadSlots)
	var chunks []*reportingExportSource
	err = db.QueryChunked(db.SortedKeys(ids), func(chunk []string) error {
		if err := groupCtx.Err(); err != nil {
			return err
		}
		out := &reportingExportSource{}
		chunks = append(chunks, out)
		g.Go(func() error { return store.loadReportingChunk(groupCtx, chunk, w, source.archiveScope, groups, out) })
		return nil
	})
	if waitErr := g.Wait(); waitErr != nil {
		return source, waitErr
	}
	if err != nil {
		return source, err
	}
	for _, chunk := range chunks {
		source.appendGroup(*chunk)
	}
	sessions := make([]activity.SessionMeta, len(source.activitySessions))
	for i, s := range source.activitySessions {
		sessions[i] = s.meta
	}
	allSessions := mergeReportingSessions(sessions, source.usageSessions)
	labels := activity.ProjectLabels(allSessions)
	if export.IsTouchReportingSchema(schemaVersion) {
		labels = nil
	}
	if afterSnapshot != nil {
		afterSnapshot()
	}
	tx, err := store.BeginReadTx(ctx)
	if err != nil {
		return source, err
	}
	defer tx.Rollback()
	source.standaloneUsage, err = store.reportingStandaloneUsageCandidatesFrom(ctx, tx, query, schemaVersion, &source)
	if err != nil {
		return source, err
	}
	if schemaVersion == export.ReportingAccountSchemaVersion {
		if err := store.loadReportingAccountUsage(ctx, tx, start, end, &source); err != nil {
			return source, err
		}
	}
	if byMachine {
		if err := loadReportingMachineIdentity(ctx, tx, schemaVersion, store.ReportingMachine, &source); err != nil {
			return source, err
		}
	}
	if len(source.cloud) > 0 {
		source.codexCloudAccounts, source.codexCloudRepeats, err = reportingCodexCloudAccountsFrom(ctx, tx, source.cloud)
		if err != nil {
			return source, err
		}
	}
	if len(labels) > 0 || export.IsTouchReportingSchema(schemaVersion) {
		source.projectObservations, err = store.ListProjectIdentityObservationsFrom(ctx, tx, labels)
		if err != nil {
			return source, err
		}
	}
	if err := tx.Commit(); err != nil {
		return source, err
	}
	if export.IsTouchReportingSchema(schemaVersion) {
		source.localProjectKeys = reportingLocalProjectKeys(source.projectObservations, source.archiveScope)
		if len(projectKeys) > 0 {
			candidates := reportingReplyCandidates(source.replies, allSessions, source.references, source.projectObservations, source.archiveScope, source.localProjectKeys, projectKeys, source.usageCandidates)
			source.replies = source.replies.forSessions(candidates)
		}
	}
	if err := source.allocateReportedCosts(); err != nil {
		return source, err
	}
	source.complete = nil
	source.cloud = nil
	source.loadStats = reportingSourceLoadStats{
		ActivitySessions:    len(source.activitySessions),
		ActivityHistoryRows: len(source.activityEvents),
		UsageSessions:       len(source.usageSessions),
		PaddedUsageRows:     len(source.usageCandidates) + len(source.standaloneUsage),
		ReplySessions:       len(source.replies),
	}
	if afterSourceLoad != nil {
		afterSourceLoad(source.observerStats())
	}
	return source, nil
}

func (source *reportingExportSource) appendGroup(group reportingExportSource) {
	source.activitySessions = append(source.activitySessions, group.activitySessions...)
	source.activityEvents = append(source.activityEvents, group.activityEvents...)
	source.usageSessions = append(source.usageSessions, group.usageSessions...)
	source.usageCandidates = append(source.usageCandidates, group.usageCandidates...)
	source.complete = append(source.complete, group.complete...)
	source.createdAt = mergeReportingMap(source.createdAt, group.createdAt)
	source.references = mergeReportingMap(source.references, group.references)
	source.replies = mergeReportingMap(source.replies, group.replies)
	source.startedInFolder = mergeReportingMap(source.startedInFolder, group.startedInFolder)
	source.cloud = mergeReportingMap(source.cloud, group.cloud)
}

func mergeReportingMap[M ~map[string]V, V any](dst, src M) M {
	if dst == nil {
		return src
	}
	maps.Copy(dst, src)
	return dst
}

// Count before opening any group read. A session larger than the budget
// still gets one coherent read of its own.
func (store *Export) loadReportingChunk(ctx context.Context, ids []string, w reportingWindow, scope export.IdentityScope, opts reportingGroupOptions, out *reportingExportSource) error {
	ph, args := db.InPlaceholders(ids)
	rows, err := store.Reader().QueryContext(ctx, "SELECT id,message_count FROM sessions WHERE id IN "+ph, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	counts := make(map[string]int, len(ids))
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return err
		}
		counts[id] = n
	}
	if err := rows.Err(); err != nil {
		return err
	}
	limit := cmp.Or(opts.size, 500)
	for len(ids) > 0 {
		n, size := 0, 0
		for n < len(ids) && (n == 0 || size+1+counts[ids[n]] <= limit) {
			size += 1 + counts[ids[n]]
			n++
		}
		group, err := store.loadReportingSessionGroup(ctx, ids[:n], w, scope)
		if err != nil {
			return err
		}
		out.appendGroup(group)
		if opts.afterGroup != nil {
			opts.afterGroup(ids[:n])
		}
		ids = ids[n:]
	}
	return nil
}

func (store *Export) loadReportingSessionGroup(ctx context.Context, ids []string, w reportingWindow, archiveScope export.IdentityScope) (reportingExportSource, error) {
	var source reportingExportSource
	tx, err := store.BeginReadTx(ctx)
	if err != nil {
		return source, err
	}
	defer tx.Rollback()
	rangeStartUTC, rangeEndUTC := w.rangeStartUTC, w.rangeEndUTC
	schemaVersion, startFolders := w.schemaVersion, w.startFolders
	sessions, activityIDs, err := store.ActivityReportSessionsFrom(
		ctx,
		tx,
		db.AnalyticsFilter{
			Timezone:         "UTC",
			IncludeSubagents: true,
			IncludeForks:     true,
		},
		rangeStartUTC,
		rangeEndUTC,
		ids,
	)
	if err != nil {
		return source, err
	}
	events, err := store.ActivityReportActivityFrom(ctx, tx, activityIDs)
	if err != nil {
		return source, err
	}
	if !export.IsTouchReportingSchema(schemaVersion) {
		events = slices.DeleteFunc(events, func(event activity.ActivityEvent) bool { return event.UsageBoundary })
	}
	createdAtRaw, createdAt, err := reportingCreatedAtFrom(ctx, tx, activityIDs)
	if err != nil {
		return source, err
	}
	terminalTimestamps, err := reportingTerminalTimestampsFrom(
		ctx, tx, activityIDs, rangeStartUTC,
	)
	if err != nil {
		return source, err
	}

	usageCandidates, err := store.QueryActivityReportUsageCandidatesFrom(ctx, tx, ids, w.lowerBound, w.upperBound, true)
	if err != nil {
		return source, err
	}
	// A reported cost belongs to the whole session, even when its carrier
	// falls outside the padded range used for ordinary usage.
	usageIDs := make(map[string]bool)
	inRange := make(map[string]bool)
	for _, candidate := range usageCandidates {
		usageIDs[candidate.Scan.SessionID] = true
		if candidate.ValidTS && !candidate.Ts.Before(w.start) && candidate.Ts.Before(w.end) {
			inRange[candidate.Scan.SessionID] = true
		}
	}
	usageSessions, err := reportingUsageSessionsFrom(ctx, tx, db.SortedKeys(usageIDs))
	if err != nil {
		return source, err
	}
	reportedIDs := make(map[string]bool)
	if err := db.QueryChunked(db.SortedKeys(inRange), func(chunk []string) error {
		placeholders, args := db.InPlaceholders(chunk)
		args = append([]any{usagedb.CopilotReportedCostSource}, args...)
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM usage_events WHERE cost_source = ? AND cost_microdollars IS NOT NULL AND session_id IN `+placeholders, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sessionID string
			if err := rows.Scan(&sessionID); err != nil {
				return err
			}
			reportedIDs[sessionID] = true
		}
		return rows.Err()
	}); err != nil {
		return source, fmt.Errorf("querying reported session costs: %w", err)
	}
	if len(reportedIDs) > 0 {
		source.complete, err = store.QueryActivityReportUsageCandidatesFrom(ctx, tx, db.SortedKeys(reportedIDs), "", "9999", true)
		if err != nil {
			return source, err
		}
		usageCandidates = slices.DeleteFunc(usageCandidates, func(row analyticsdb.ActivityReportUsageCandidate) bool {
			return reportedIDs[row.Scan.SessionID]
		})
	}
	maxMessageTimestamp := make(map[string]string, len(activityIDs))
	for _, event := range events {
		if event.Timestamp > maxMessageTimestamp[event.SessionID] {
			maxMessageTimestamp[event.SessionID] = event.Timestamp
		}
	}
	activitySessions := make([]reportingSourceSession, 0, len(sessions))
	for _, session := range sessions {
		startTimestamp := session.StartedAt
		if startTimestamp == "" {
			startTimestamp = createdAtRaw[session.SessionID]
		}
		endTimestamp := session.EndedAt
		if endTimestamp == "" {
			endTimestamp = maxMessageTimestamp[session.SessionID]
			if endTimestamp == "" {
				endTimestamp = startTimestamp
			}
		}
		activitySessions = append(activitySessions, reportingSourceSession{
			meta:              session,
			effectiveStart:    startTimestamp,
			effectiveEnd:      endTimestamp,
			terminalTimestamp: terminalTimestamps[session.SessionID],
		})
	}

	allSessions := mergeReportingSessions(sessions, usageSessions)

	if export.IsCursorReportingSchema(schemaVersion) {
		var cloudIDs []string
		for _, session := range allSessions {
			if session.Agent == string(parser.AgentCodexCloud) {
				cloudIDs = append(cloudIDs, session.SessionID)
			}
		}
		if len(cloudIDs) > 0 {
			source.cloud = make(map[string]reportingCloudCopy)
			if err := loadReportingCloudCopies(ctx, tx, cloudIDs, source.cloud); err != nil {
				return source, err
			}
		}
	}
	var references map[string]export.ProjectReference
	if export.IsJointReportingSchema(schemaVersion) {
		references, err = store.reportingSessionReferences(ctx, tx, allSessions, archiveScope)
		if err != nil {
			return source, err
		}
	}

	if export.IsTouchReportingSchema(schemaVersion) {
		source.replies, err = loadReportingReplies(ctx, tx, allSessions)
		if err != nil {
			return source, err
		}
	}
	if len(startFolders) > 0 {
		folders := make(map[string]bool, len(startFolders))
		for _, folder := range startFolders {
			folders[folder] = true
		}
		source.startedInFolder = make(map[string]bool)
		ids := make([]string, len(allSessions))
		for i, session := range allSessions {
			ids[i] = session.SessionID
		}
		if err := db.QueryChunked(ids, func(chunk []string) error {
			placeholders, args := db.InPlaceholders(chunk)
			rows, err := tx.QueryContext(ctx, `SELECT id, start_cwd FROM sessions WHERE id IN `+placeholders, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id, cwd string
				if err := rows.Scan(&id, &cwd); err != nil {
					return err
				}
				if folders[cwd] {
					source.startedInFolder[id] = true
				}
			}
			return rows.Err()
		}); err != nil {
			return source, fmt.Errorf("querying reporting start folders: %w", err)
		}
	}

	source.activitySessions = activitySessions
	source.activityEvents = events
	source.usageSessions = usageSessions
	source.usageCandidates = usageCandidates

	source.createdAt = createdAt
	source.references = references
	return source, tx.Commit()
}

func (source *reportingExportSource) allocateReportedCosts() error {
	complete := source.complete
	if len(complete) == 0 {
		return nil
	}
	rateMemo := source.rateMemo
	spans := make(map[string][2]time.Time)
	for _, candidate := range complete {
		if !candidate.ValidTS {
			continue
		}
		day := candidate.Ts.UTC().Truncate(24 * time.Hour)
		span := spans[candidate.Scan.SessionID]
		if span[0].IsZero() || day.Before(span[0]) {
			span[0] = day
		}
		if day.After(span[1]) {
			span[1] = day
		}
		spans[candidate.Scan.SessionID] = span
	}
	rows, _, err := analyticsdb.MaterializeActivityReportUsageCandidates(complete, nil, nil, nil, rateMemo.Resolver, rateMemo, false)
	if err != nil {
		return err
	}
	source.reportedUsage = make(map[time.Time][]activity.UsageRow)
	bySession := make(map[string][]activity.UsageRow)
	for _, row := range rows {
		bySession[row.SessionID] = append(bySession[row.SessionID], row)
	}
	for _, id := range db.SortedKeys(spans) {
		span := spans[id]
		end := span[1].Add(24 * time.Hour)
		selected, err := finalizeReportingUsage(activity.Query{RangeStart: span[0], RangeEnd: end, EffectiveEnd: end}, bySession[id], nil)
		if err != nil {
			return err
		}
		selected, err = allocateReportingUsageCosts(selected)
		if err != nil {
			return err
		}
		for _, row := range selected {
			at, err := db.ParseTimestamp(row.Timestamp)
			if err != nil {
				return fmt.Errorf("parsing selected reported usage timestamp: %w", err)
			}
			day := at.UTC().Truncate(24 * time.Hour)
			source.reportedUsage[day] = append(source.reportedUsage[day], row)
		}
	}

	return nil
}

func (src reportingExportSource) forDate(
	date, end time.Time,
) reportingDaySource {
	startBound, endBound := reportingRangeStringBounds(date, end)
	selectedSessions := filterReportingRows(src.activitySessions, func(candidate *reportingSourceSession) bool {
		eligible := candidate.effectiveEnd >= startBound || candidate.terminalTimestamp >= startBound
		return eligible && candidate.effectiveStart < endBound
	})
	activitySessions := make([]activity.SessionMeta, len(selectedSessions))
	activityIDs := make([]string, len(selectedSessions))
	selected := make(map[string]struct{}, len(selectedSessions))
	for i, candidate := range selectedSessions {
		activitySessions[i] = candidate.meta
		activityIDs[i] = candidate.meta.SessionID
		selected[candidate.meta.SessionID] = struct{}{}
	}

	activityEvents := filterReportingRows(src.activityEvents, func(event *activity.ActivityEvent) bool {
		_, ok := selected[event.SessionID]
		return ok
	})

	lowerBound := usagedb.PaddedUTCBound(date.Format(time.RFC3339), -14)
	upperBound := usagedb.PaddedUTCBound(end.Format(time.RFC3339), 14)
	usageCandidates := filterReportingRows(src.usageCandidates, func(candidate *analyticsdb.ActivityReportUsageCandidate) bool {
		return candidate.Scan.Ts >= lowerBound && candidate.Scan.Ts <= upperBound
	})
	reportedUsage := src.reportedUsage[date]
	usageIDs := make(map[string]struct{}, len(usageCandidates))
	for i := range usageCandidates {
		if id := usageCandidates[i].Scan.SessionID; id != "" {
			usageIDs[id] = struct{}{}
		}
	}
	for _, row := range reportedUsage {
		usageIDs[row.SessionID] = struct{}{}
	}
	usageSessions := filterReportingRows(src.usageSessions, func(session *activity.SessionMeta) bool {
		_, ok := usageIDs[session.SessionID]
		return ok
	})
	standaloneUsage := filterReportingRows(src.standaloneUsage, func(row *activity.UsageRow) bool {
		return row.Timestamp >= lowerBound && row.Timestamp <= upperBound
	})
	var accountUsage []reportingAccountRow
	for _, row := range src.accountUsage {
		if !row.at.Before(date) && row.at.Before(end) {
			accountUsage = append(accountUsage, row)
		}
	}

	allSessions := mergeReportingSessions(activitySessions, usageSessions)
	labels := activity.ProjectLabels(allSessions)
	labelSet := make(map[string]struct{}, len(labels))
	for _, label := range labels {
		labelSet[label] = struct{}{}
	}
	observations := filterReportingRows(src.projectObservations, func(observation *export.ProjectIdentityObservation) bool {
		_, ok := labelSet[observation.Project]
		return ok
	})
	projects := export.BuildProjectsMapWithScope(
		labels, observations, src.archiveScope,
	)
	references := make(map[string]export.ProjectReference, len(allSessions))
	for _, session := range allSessions {
		if reference, ok := src.references[session.SessionID]; ok {
			references[session.SessionID] = reference
		}
	}
	createdAt := make(map[string]time.Time, len(activityIDs))
	for _, id := range activityIDs {
		if created, ok := src.createdAt[id]; ok {
			createdAt[id] = created
		}
	}
	return reportingDaySource{
		replies:            src.replies.forSessions(allSessions),
		archiveScope:       src.archiveScope,
		localMachineID:     src.localMachineID,
		reportingMachineID: src.reportingMachineID,
		machineAliases:     src.machineAliases,
		archiveID:          src.archiveScope.ArchiveID,
		activitySessions:   activitySessions,
		activityIDs:        activityIDs,
		activityEvents:     activityEvents,
		usageSessions:      usageSessions,
		usageCandidates:    usageCandidates,
		reportedUsage:      reportedUsage,
		standaloneUsage:    standaloneUsage,
		accountUsage:       accountUsage,
		cursorEvents:       filterReportingRows(src.cursorEvents, func(row *reportingCursorEventRow) bool { return !row.at.Before(date) && row.at.Before(end) }),
		cursorPolls:        filterReportingRows(src.cursorPolls, func(row *reportingCursorPollRow) bool { return !row.at.Before(date) && row.at.Before(end) }),
		pricing:            src.pricing,
		pricingDigest:      src.pricingDigest,
		rateMemo:           src.rateMemo,
		createdAt:          createdAt,
		projects:           projects,
		references:         references,
		localProjectKeys:   src.localProjectKeys,

		codexCloudAccounts: src.codexCloudAccounts,
		codexCloudRepeats:  src.codexCloudRepeats,
		startedInFolder:    src.startedInFolder,
	}
}

// filterReportingRows copies the rows that keep accepts into a slice with no
// spare capacity. A digest calls forDate once per date over source rows loaded
// for the whole range, so sizing each date's copy by the source would allocate
// about the range's rows for every date and multiply the digest's peak memory.
func filterReportingRows[T any](rows []T, keep func(*T) bool) []T {
	count := 0
	for i := range rows {
		if keep(&rows[i]) {
			count++
		}
	}
	out := make([]T, 0, count)
	for i := range rows {
		if keep(&rows[i]) {
			out = append(out, rows[i])
		}
	}
	return out
}

func reportingRangeStringBounds(start, end time.Time) (string, string) {
	const layout = "2006-01-02T15:04:05"
	return start.UTC().Format(layout), end.UTC().Format(layout)
}

func reportingCreatedAtFrom(
	ctx context.Context,
	q db.SessionExportQuerier,
	ids []string,
) (map[string]string, map[string]time.Time, error) {
	rawValues := make(map[string]string, len(ids))
	parsedValues := make(map[string]time.Time, len(ids))
	if err := db.QueryChunked(ids, func(chunk []string) error {
		placeholders, args := db.InPlaceholders(chunk)
		rows, err := q.QueryContext(
			ctx,
			`SELECT id, created_at FROM sessions WHERE id IN `+placeholders,
			args...,
		)
		if err != nil {
			return fmt.Errorf("querying reporting session creation times: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, raw string
			if err := rows.Scan(&id, &raw); err != nil {
				return fmt.Errorf("scanning reporting session creation time: %w", err)
			}
			rawValues[id] = raw
			if created, err := db.ParseTimestamp(raw); err == nil {
				parsedValues[id] = created.UTC()
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating reporting session creation times: %w", err)
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	return rawValues, parsedValues, nil
}

type reportingCloudCopy struct {
	account string
	newest  time.Time
	tokens  int64
}

func loadReportingCloudCopies(ctx context.Context, q db.SessionExportQuerier, ids []string, copies map[string]reportingCloudCopy) error {
	return db.QueryChunked(ids, func(chunk []string) error {
		placeholders, args := db.InPlaceholders(chunk)
		rows, err := q.QueryContext(ctx,
			`SELECT s.id, COALESCE(s.file_path, ''), COALESCE(a.account_key, ''),
				COALESCE((SELECT MAX(m.timestamp) FROM messages m WHERE m.session_id = s.id), ''),
				(SELECT COALESCE(SUM(ue.input_tokens + ue.output_tokens +
					ue.cache_creation_input_tokens + ue.cache_read_input_tokens), 0)
					FROM usage_events ue WHERE ue.session_id = s.id)
			FROM sessions s LEFT JOIN codex_cloud_accounts a ON a.session_id = s.id WHERE s.id IN `+placeholders,
			args...,
		)
		if err != nil {
			return fmt.Errorf("querying reporting Codex cloud copies: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, path, imported, last string
			var total int64
			if err := rows.Scan(&id, &path, &imported, &last, &total); err != nil {
				return fmt.Errorf("scanning reporting Codex cloud copy: %w", err)
			}
			newest, _ := time.Parse(time.RFC3339Nano, last)
			copies[id] = reportingCloudCopy{cmp.Or(parser.CodexCloudAccountFromPath(path), imported), newest, total}
		}
		return rows.Err()
	})
}

// reportingCodexCloudAccountsFrom maps each Codex cloud session to its
// account key: the directory of its mirror file, or for a chat imported
// from another computer's artifacts, the key import recorded. A session
// with neither is left out and stays under its machine.
//
// An archive that fetched a chat and also imported another computer's copy
// holds it under several session IDs. Every copy in the archive is a
// candidate, whatever range the export covers, so a daily export and a
// multi-day digest choose the same copies. The account reports the
// activity of the copy with the newest message, or the local copy when
// they tie. Only the computer that watched a chat run captures its token
// usage, and each copy's usage events add up to the running total that
// computer saw. The account therefore reports the usage of the copy with
// the most tokens, with the same tie-breaks, under the activity copy's ID.
func reportingCodexCloudAccountsFrom(ctx context.Context, q db.SessionExportQuerier, loaded map[string]reportingCloudCopy) (map[string]string, reportingCodexCloudRepeats, error) {
	// Imported IDs are the origin, "~", and the fetching computer's ID.
	native := func(id string) string { return id[strings.LastIndex(id, "~")+1:] }
	inRange := make(map[string]bool)
	for id := range loaded {
		inRange[native(id)] = true
	}
	rows, err := q.QueryContext(ctx, `SELECT id FROM sessions WHERE agent = ? AND deleted_at IS NULL`, string(parser.AgentCodexCloud))
	if err != nil {
		return nil, reportingCodexCloudRepeats{}, err
	}
	ids, err := db.ScanStrings(rows)
	if err != nil {
		return nil, reportingCodexCloudRepeats{}, err
	}
	missing := slices.DeleteFunc(ids, func(id string) bool {
		_, ok := loaded[id]
		return ok || !inRange[native(id)]
	})
	if err := loadReportingCloudCopies(ctx, q, missing, loaded); err != nil {
		return nil, reportingCodexCloudRepeats{}, err
	}
	accounts := make(map[string]string)
	copies := make(map[[2]string][]string)
	for id, copy := range loaded {
		if copy.account == "" {
			continue
		}
		accounts[id] = copy.account
		chat := [2]string{copy.account, native(id)}
		copies[chat] = append(copies[chat], id)
	}
	// Each rank is positive when copy a should be reported over copy b.
	activityRank := func(a, b string) int {
		return cmp.Or(
			loaded[a].newest.Compare(loaded[b].newest),
			cmp.Compare(strings.Count(b, "~"), strings.Count(a, "~")),
			strings.Compare(b, a),
		)
	}
	usageRank := func(a, b string) int {
		return cmp.Or(cmp.Compare(loaded[a].tokens, loaded[b].tokens), activityRank(a, b))
	}
	repeats := reportingCodexCloudRepeats{
		activity:   make(map[string]bool),
		usageOwner: make(map[string]string),
	}
	for _, ids := range copies {
		if len(ids) < 2 {
			continue
		}
		activityCopy := slices.MaxFunc(ids, activityRank)
		usageCopy := slices.MaxFunc(ids, usageRank)
		for _, id := range ids {
			repeats.activity[id] = id != activityCopy
			repeats.usageOwner[id] = ""
		}
		repeats.usageOwner[usageCopy] = activityCopy
	}
	return accounts, repeats, nil
}

func reportingTerminalTimestampsFrom(
	ctx context.Context,
	q db.SessionExportQuerier,
	ids []string,
	lowerBound string,
) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	err := db.QueryChunked(ids, func(chunk []string) error {
		placeholders, args := db.InPlaceholders(chunk)
		args = append(args, lowerBound)
		rows, err := q.QueryContext(ctx, `
			SELECT session_id, MAX(timestamp)
			FROM tool_result_events
			WHERE session_id IN `+placeholders+`
				AND source = 'tool_execution'
				AND status IN ('completed', 'errored')
				AND timestamp IS NOT NULL
				AND timestamp != ''
				AND agentsview_timestamp_unix_micro(timestamp) IS NOT NULL
				AND timestamp >= ?
			GROUP BY session_id`, args...)
		if err != nil {
			return fmt.Errorf("querying reporting terminal timestamps: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, timestamp string
			if err := rows.Scan(&id, &timestamp); err != nil {
				return fmt.Errorf("scanning reporting terminal timestamp: %w", err)
			}
			out[id] = timestamp
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating reporting terminal timestamps: %w", err)
		}
		return nil
	})
	return out, err
}

func (src reportingExportSource) observerStats() reportingSourceLoadStats {
	return src.loadStats
}
