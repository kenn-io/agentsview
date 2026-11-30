package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

// ReportingExportOptions selects one UTC calendar date and fixes the current
// time used to decide which hours have closed.
type ReportingExportOptions struct {
	ByMachine     bool
	Date          time.Time
	Now           time.Time
	SchemaVersion int
	ProjectKeys   []string
	Bucket        string

	// afterSnapshot is a deterministic test seam for proving that every source
	// read uses the transaction established before this callback.
	afterSnapshot   func()
	afterSourceLoad func(reportingSourceLoadStats)
}

// ReportingDigestExportOptions selects an inclusive UTC date range and fixes
// the current time used to decide which hours have closed.
type ReportingDigestExportOptions struct {
	ByMachine     bool
	From          time.Time
	To            time.Time
	Now           time.Time
	SchemaVersion int
	ProjectKeys   []string
	Bucket        string

	afterSnapshot   func()
	afterSourceLoad func(reportingSourceLoadStats)
}

type resolvedReportingDate struct {
	date      time.Time
	end       time.Time
	hourCount int
	complete  bool
}

// ExportReportingDay builds an hourly reporting document from one read
// transaction. Only closed UTC hours are included for the current date.
func (db *DB) ExportReportingDay(
	ctx context.Context, opts ReportingExportOptions,
) (export.ReportingDay, error) {
	schemaVersion := opts.SchemaVersion
	if schemaVersion == 0 {
		schemaVersion = export.ReportingSchemaVersion
	}
	if !export.IsSupportedReportingSchemaVersion(schemaVersion) {
		return export.ReportingDay{}, fmt.Errorf(
			"unsupported reporting schema version %d", schemaVersion,
		)
	}
	if export.IsAccountReportingSchema(schemaVersion) && !opts.ByMachine {
		return export.ReportingDay{}, fmt.Errorf("reporting schema %d requires --by-machine", schemaVersion)
	}
	if err := export.ValidateReportingProjectScope(schemaVersion, opts.ProjectKeys); err != nil {
		return export.ReportingDay{}, err
	}
	bucket, err := export.ParseReportingBucket(schemaVersion, opts.Bucket)
	if err != nil {
		return export.ReportingDay{}, err
	}
	date, _, hourCount, complete, err := resolveReportingExportRange(opts)
	if err != nil {
		return export.ReportingDay{}, err
	}

	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return export.ReportingDay{}, fmt.Errorf("begin reporting snapshot: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var snapshotMarker int
	if err := tx.QueryRowContext(
		ctx, "SELECT COUNT(*) FROM archive_metadata",
	).Scan(&snapshotMarker); err != nil {
		return export.ReportingDay{}, fmt.Errorf("establish reporting snapshot: %w", err)
	}
	if opts.afterSnapshot != nil {
		opts.afterSnapshot()
	}

	source, err := db.loadReportingExportSource(
		ctx, tx, date, date.Add(time.Duration(hourCount)*time.Hour), schemaVersion,
	)
	if err != nil {
		return export.ReportingDay{}, err
	}
	if schemaVersion == export.ReportingAccountSchemaVersion {
		if err := db.loadReportingAccountUsage(ctx, tx, date, date.Add(time.Duration(hourCount)*time.Hour), &source); err != nil {
			return export.ReportingDay{}, err
		}
	}
	if opts.afterSourceLoad != nil {
		opts.afterSourceLoad(source.observerStats())
	}
	if opts.ByMachine {
		if err := loadReportingMachineIdentity(ctx, tx, schemaVersion, db.reportingMachine, &source); err != nil {
			return export.ReportingDay{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return export.ReportingDay{}, fmt.Errorf("commit reporting snapshot: %w", err)
	}

	hours, err := reportingHoursFromSource(
		ctx, source.forDate(date, date.Add(time.Duration(hourCount)*time.Hour)),
		date, hourCount, schemaVersion, opts.ProjectKeys, bucket,
	)
	if err != nil {
		return export.ReportingDay{}, err
	}
	day := export.ReportingDay{
		SchemaVersion: schemaVersion,
		Date:          date.Format("2006-01-02"),
		Complete:      complete,
		Hours:         hours,
	}
	if export.IsJointReportingSchema(schemaVersion) {
		day.BucketSeconds = int(bucket / time.Second)
	}
	day, _, err = export.FinalizeReportingDay(day)
	if err != nil {
		return export.ReportingDay{}, fmt.Errorf("finalize reporting date: %w", err)
	}
	return day, nil
}

// ExportReportingDigest builds compact day projections from one read
// transaction. Daily usage survivor selection and allocation still run once
// for each date after its source rows are narrowed in memory.
func (db *DB) ExportReportingDigest(
	ctx context.Context, opts ReportingDigestExportOptions,
) ([]export.ReportingDigestDay, error) {
	schemaVersion := opts.SchemaVersion
	if schemaVersion == 0 {
		schemaVersion = export.ReportingSchemaVersion
	}
	if !export.IsSupportedReportingSchemaVersion(schemaVersion) {
		return nil, fmt.Errorf(
			"unsupported reporting schema version %d", schemaVersion,
		)
	}
	if export.IsAccountReportingSchema(schemaVersion) && !opts.ByMachine {
		return nil, fmt.Errorf("reporting schema %d requires --by-machine", schemaVersion)
	}
	if err := export.ValidateReportingProjectScope(schemaVersion, opts.ProjectKeys); err != nil {
		return nil, err
	}
	bucket, err := export.ParseReportingBucket(schemaVersion, opts.Bucket)
	if err != nil {
		return nil, err
	}
	from, err := normalizeReportingDate(opts.From)
	if err != nil {
		return nil, err
	}
	to, err := normalizeReportingDate(opts.To)
	if err != nil {
		return nil, err
	}
	if from.After(to) {
		return nil, errors.New("reporting date range must not be reversed")
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()

	dates := make([]resolvedReportingDate, 0, int(to.Sub(from)/(24*time.Hour))+1)
	unionEnd := from
	for date := from; !date.After(to); date = date.Add(24 * time.Hour) {
		resolvedDate, _, hourCount, complete, resolveErr := resolveReportingExportRange(ReportingExportOptions{
			Date: date,
			Now:  now,
		})
		if resolveErr != nil {
			return nil, resolveErr
		}
		end := resolvedDate.Add(time.Duration(hourCount) * time.Hour)
		dates = append(dates, resolvedReportingDate{
			date: resolvedDate, end: end,
			hourCount: hourCount, complete: complete,
		})
		if end.After(unionEnd) {
			unionEnd = end
		}
	}

	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin reporting snapshot: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()
	var snapshotMarker int
	if err := tx.QueryRowContext(
		ctx, "SELECT COUNT(*) FROM archive_metadata",
	).Scan(&snapshotMarker); err != nil {
		return nil, fmt.Errorf("establish reporting snapshot: %w", err)
	}
	if opts.afterSnapshot != nil {
		opts.afterSnapshot()
	}
	source, err := db.loadReportingExportSource(
		ctx, tx, from, unionEnd, schemaVersion,
	)
	if err != nil {
		return nil, err
	}
	if schemaVersion == export.ReportingAccountSchemaVersion {
		if err := db.loadReportingAccountUsage(ctx, tx, from, unionEnd, &source); err != nil {
			return nil, err
		}
	}
	if opts.afterSourceLoad != nil {
		opts.afterSourceLoad(source.observerStats())
	}
	if opts.ByMachine {
		if err := loadReportingMachineIdentity(ctx, tx, schemaVersion, db.reportingMachine, &source); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit reporting snapshot: %w", err)
	}

	days := make([]export.ReportingDigestDay, 0, len(dates))
	for _, resolved := range dates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hours, renderErr := reportingHoursFromSource(
			ctx,
			source.forDate(resolved.date, resolved.end),
			resolved.date,
			resolved.hourCount,
			schemaVersion,
			opts.ProjectKeys,
			bucket,
		)
		if renderErr != nil {
			return nil, renderErr
		}
		day := export.ReportingDay{
			SchemaVersion: schemaVersion,
			Date:          resolved.date.Format("2006-01-02"),
			Complete:      resolved.complete,
			Hours:         hours,
		}
		if export.IsJointReportingSchema(schemaVersion) {
			day.BucketSeconds = int(bucket / time.Second)
		}
		day, _, err = export.FinalizeReportingDay(day)
		if err != nil {
			return nil, fmt.Errorf("finalize reporting date: %w", err)
		}
		days = append(days, reportingDigestDayFromDay(day))
	}
	return days, nil
}

func normalizeReportingDate(date time.Time) (time.Time, error) {
	_, offset := date.Zone()
	if offset != 0 || date.Hour() != 0 || date.Minute() != 0 ||
		date.Second() != 0 || date.Nanosecond() != 0 {
		return time.Time{}, errors.New("reporting date must be UTC midnight")
	}
	return date.UTC(), nil
}

func reportingDigestDayFromDay(day export.ReportingDay) export.ReportingDigestDay {
	hourDigests := make([]string, len(day.Hours))
	for i := range day.Hours {
		hourDigests[i] = day.Hours[i].Digest
	}
	return export.ReportingDigestDay{
		Date:        day.Date,
		Complete:    day.Complete,
		HasData:     day.HasData,
		DayDigest:   day.Digest,
		HourDigests: hourDigests,
	}
}

func reportingHoursFromSource(
	ctx context.Context,
	source reportingDaySource,
	date time.Time,
	hourCount, schemaVersion int,
	projectKeys []string,
	bucket time.Duration,
) ([]export.ReportingHour, error) {
	hours, err := reportingHoursFromMachineSource(ctx, source, date, hourCount, schemaVersion, projectKeys, bucket, "")
	if err != nil || source.localMachineID == "" {
		return hours, err
	}
	localMachineID := source.machineID("local", schemaVersion)
	if source.reportingMachineID != "" {
		localMachineID = source.reportingMachineID
	}
	machines := map[string]bool{localMachineID: true}
	for _, session := range mergeReportingSessions(source.activitySessions, source.usageSessions) {
		for _, origin := range []string{source.sessionOrigin(session, schemaVersion), source.usageOrigin(session, schemaVersion)} {
			if origin != "" {
				machines[origin] = true
			}
		}
	}
	if len(source.standaloneUsage) > 0 {
		machines[source.machineID("", schemaVersion)] = true
	}
	for i := range hours {
		hours[i].LocalMachineID = localMachineID
		hours[i].Machines = make(map[string]export.ReportingHour, len(machines))
	}
	for machine := range machines {
		parts, err := reportingHoursFromMachineSource(ctx, source, date, hourCount, schemaVersion, projectKeys, bucket, machine)
		if err != nil {
			return nil, err
		}
		for i, part := range parts {
			part, _, err = export.FinalizeReportingHour(part)
			if err != nil {
				return nil, err
			}
			hours[i].Machines[machine] = part
		}
	}
	if len(projectKeys) == 0 {
		type accountHour struct {
			account string
			index   int
		}
		groups := map[accountHour][]activity.UsageRow{}
		polled := map[accountHour]string{}
		for _, row := range source.accountUsage {
			index, ok := reportingHourIndex(date, date.Add(time.Duration(hourCount)*time.Hour), row.at)
			if !ok {
				continue
			}
			key := accountHour{row.account, index}
			if !row.empty {
				groups[key] = append(groups[key], row.usage)
			} else if _, ok := groups[key]; !ok {
				groups[key] = nil
			}
			polled[key] = row.polledAt
		}
		for key, rows := range groups {
			start := date.Add(time.Duration(key.index) * time.Hour)
			part := quietReportingHour(start, schemaVersion, bucket)
			part.BucketSeconds = int(bucket / time.Second)
			part.Joint, err = jointReportingHour(start, bucket, nil, nil, rows, nil, nil, nil, nil)
			if err != nil {
				return nil, err
			}
			part.PolledAt = polled[key]
			part.Usage, part.HasData, err = reportingUsageForHour(start, start.Add(time.Hour), rows, nil, nil)
			if err != nil {
				return nil, err
			}
			part, _, err = export.FinalizeReportingHour(part)
			if err != nil {
				return nil, err
			}
			hours[key.index].Machines[key.account] = part
		}
	}
	if export.IsCursorReportingSchema(schemaVersion) && len(projectKeys) == 0 {
		for _, row := range source.cursorEvents {
			if index, ok := reportingHourIndex(date, date.Add(time.Duration(hourCount)*time.Hour), row.at); ok {
				hours[index].CursorEvents = append(hours[index].CursorEvents, row.event)
			}
		}
		for _, row := range source.cursorPolls {
			if index, ok := reportingHourIndex(date, date.Add(time.Duration(hourCount)*time.Hour), row.at); ok {
				hours[index].CursorPolls = append(hours[index].CursorPolls, row.poll)
			}
		}
	}
	for i := range hours {
		hours[i], _, err = export.FinalizeReportingHour(hours[i])
		if err != nil {
			return nil, err
		}
	}
	return hours, nil
}

func reportingHoursFromMachineSource(
	ctx context.Context, source reportingDaySource, date time.Time,
	hourCount, schemaVersion int, projectKeys []string, bucket time.Duration, machine string,
) ([]export.ReportingHour, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hours := make([]export.ReportingHour, hourCount)
	if hourCount == 0 {
		return hours, nil
	}
	end := date.Add(time.Duration(hourCount) * time.Hour)
	query, err := activity.ResolveQuery(activity.QueryInput{
		Preset:   "custom",
		From:     date.Format(time.RFC3339),
		To:       end.Format(time.RFC3339),
		Timezone: "UTC",
	}, end)
	if err != nil {
		return nil, fmt.Errorf("resolve reporting snapshot range: %w", err)
	}
	// Preserve the shared range and inactivity-gap policy. Export bucket sizes
	// have their own validated complete-hour contract, separate from UI presets.
	query.Bucket = activity.BucketSpec{Unit: activity.BucketMinute, NominalSeconds: int(bucket / time.Second)}
	resolver := export.NewPricingResolver(source.pricing)
	sessionUsageCandidates := source.usageCandidates
	sessionUsage, _, err := materializeActivityReportUsageCandidates(
		sessionUsageCandidates, nil, nil, nil, resolver,
	)
	if err != nil {
		return nil, err
	}
	standaloneUsage := source.standaloneUsage
	if machine == "" {
		standaloneUsage = slices.Clone(standaloneUsage)
		for _, row := range source.accountUsage {
			standaloneUsage = append(standaloneUsage, row.usage)
		}
	} else if export.IsCursorReportingSchema(schemaVersion) {
		standaloneUsage = slices.DeleteFunc(slices.Clone(standaloneUsage), func(row activity.UsageRow) bool { return row.Agent == "cursor" })
	}
	usage := append(
		append([]activity.UsageRow(nil), sessionUsage...),
		standaloneUsage...,
	)
	sessions := source.activitySessions
	ids := source.activityIDs
	events := source.activityEvents
	usageSessions := source.usageSessions
	allSessions := mergeReportingSessions(sessions, usageSessions)
	sessionByID := make(map[string]activity.SessionMeta, len(allSessions))
	for _, session := range allSessions {
		sessionByID[session.SessionID] = session
	}
	usage, err = finalizeReportingUsage(
		query, usage, sessionByID,
	)
	if err != nil {
		return nil, err
	}
	projects := source.projects
	if machine != "" {
		sessions = slices.DeleteFunc(slices.Clone(sessions), func(s activity.SessionMeta) bool { return source.sessionOrigin(s, schemaVersion) != machine })
		ids = make([]string, 0, len(sessions))
		for _, session := range sessions {
			ids = append(ids, session.SessionID)
		}
		events = slices.DeleteFunc(slices.Clone(events), func(e activity.ActivityEvent) bool {
			return source.sessionOrigin(sessionByID[e.SessionID], schemaVersion) != machine
		})
		usage = slices.DeleteFunc(source.codexCloudUsage(slices.Clone(usage), sessionByID), func(u activity.UsageRow) bool {
			return source.usageOrigin(sessionByID[u.SessionID], schemaVersion) != machine
		})
	}
	var references map[string]export.ProjectReference
	var groupLabels map[string]string
	var replies reportingReplies
	if export.IsJointReportingSchema(schemaVersion) {
		sessionReferences := source.references
		if schemaVersion == export.ReportingTouchSchemaVersion {
			projects = maps.Clone(projects)
			sessionReferences = maps.Clone(source.references)
			localEntry := export.BuildProjectsMapWithScope([]string{"Local repository"}, nil, source.archiveScope)["Local repository"]
			projects["Local repository"] = localEntry
			for id, session := range sessionByID {
				ref := sessionReferences[id]
				if ref.Identity == nil || ref.Identity.Kind != export.ProjectKindMachineRoot {
					continue
				}
				session.Project = "Local repository"
				sessionByID[id] = session
				ref.ProjectKey = localEntry.ProjectKey
				sessionReferences[id] = ref
			}
		}
		projects, references, groupLabels = partitionReportingProjects(sessionByID, projects, sessionReferences)
		if schemaVersion == export.ReportingTouchSchemaVersion {
			for id, session := range sessionByID {
				ref := references[id]
				if ref.Identity != nil {
					if ref.Identity.Kind == export.ProjectKindMachineRoot {
						groupLabels[session.Project] = ref.Identity.Key
					}
					continue
				}
				if groupLabels[session.Project] == "" {
					continue
				}
				entry := projects[session.Project]
				entry.DisplayLabel = "Local repository"
				projects[session.Project] = entry
			}
			replies = source.replies.partitionTouches(source.archiveScope, projects, groupLabels)
		}
		sessions = slices.Clone(sessions)
		for i := range sessions {
			sessions[i] = sessionByID[sessions[i].SessionID]
		}
		if schemaVersion != export.ReportingTouchSchemaVersion {
			sessions, ids, events, usage = scopeJointReporting(sessions, events, usage, sessionByID, projects, projectKeys)
		} else if len(projectKeys) > 0 {
			sessions, ids, events, usage = scopeTouchReporting(sessions, events, usage, sessionByID, replies, projectKeys)
		}
		for i := range sessions {
			sessions[i].ProjectKey = export.ProjectKeyForEntry(projects[sessions[i].Project])
		}
	}
	activityIDs := reportingSessionIDSet(ids)
	activityUsage := reportingActivityUsage(usage, activityIDs)
	createdAt := source.createdAt
	gapCap := time.Duration(query.GapCapSeconds) * time.Second
	firstSeen := buildReportingFirstSeen(
		date,
		end,
		gapCap,
		sessions,
		createdAt,
		events,
		activityUsage,
		groupLabels,
	)
	// Pair once for the whole range. Prior-model inheritance does not depend on
	// the pruning window, and each hour's window [hourStart-gapCap, hourEnd)
	// lies inside the daily one, so the start-ordered subslice for an hour
	// equals pairing that hour on its own.
	dayCandidates := activity.PairActivityEvents(events, date, end, gapCap)
	selectedProjects := make(map[string]bool, len(projectKeys))
	for _, key := range projectKeys {
		selectedProjects[key] = true
	}
	if schemaVersion == export.ReportingTouchSchemaVersion && len(projectKeys) > 0 {
		_, scopedCandidates, scopedUsage, virtual := virtualReportingContributions(query, sessionByID, dayCandidates, activityUsage, replies, selectedProjects)
		firstSeen = scopedReplyFirstSeen(date, end, sessionByID, virtual, scopedCandidates, scopedUsage, groupLabels)
	}
	candidateStartsAt := func(c activity.IntervalCandidate, at time.Time) int {
		return c.Start.Compare(at)
	}
	for i := range hours {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hourStart := date.Add(time.Duration(i) * time.Hour)
		hourEnd := hourStart.Add(time.Hour)
		var candidates []activity.IntervalCandidate
		if len(dayCandidates) > 0 {
			first, _ := slices.BinarySearchFunc(dayCandidates, hourStart.Add(-gapCap), candidateStartsAt)
			last, _ := slices.BinarySearchFunc(dayCandidates, hourEnd, candidateStartsAt)
			candidates = dayCandidates[first:last:last]
		}
		hourSessions, hourCandidates, hourUsage, hourActivityUsage := sessions, candidates, usage, activityUsage
		hourByID, hourReferences := sessionByID, references
		if schemaVersion == export.ReportingTouchSchemaVersion {
			// One attributed pass: each reply's contributions run under a
			// virtual session per charged project.
			hourQuery := query
			hourQuery.RangeStart, hourQuery.RangeEnd, hourQuery.EffectiveEnd = hourStart, hourEnd, hourEnd
			var virtualSessions []activity.SessionMeta
			virtualSessions, hourCandidates, hourUsage, hourByID = virtualReportingContributions(hourQuery, sessionByID, candidates, usage, replies, selectedProjects)
			active := make(map[string]struct{})
			hourSessions = slices.DeleteFunc(virtualSessions, func(session activity.SessionMeta) bool {
				original, _, _ := strings.Cut(session.SessionID, "\x00")
				_, ok := activityIDs[original]
				if ok {
					active[session.SessionID] = struct{}{}
				}
				return !ok
			})
			hourActivityUsage = reportingActivityUsage(hourUsage, active)
			hourReferences = make(map[string]export.ProjectReference, len(hourByID))
			for id, session := range hourByID {
				entry := projects[session.Project]
				hourReferences[id] = export.ProjectReference{ProjectKey: session.Project, Resolution: entry.Resolution, Identity: entry.Identity}
			}
		}
		aggregate := activity.AggregateCandidates
		if export.IsJointReportingSchema(schemaVersion) {
			aggregate = activity.AggregateCandidatesWithJointActivity
		}
		report, aggregateErr := aggregate(ctx, activity.Params{
			RangeStart:    hourStart,
			RangeEnd:      hourEnd,
			Loc:           time.UTC,
			EffectiveEnd:  hourEnd,
			GapCapSeconds: query.GapCapSeconds,
			Bucket:        query.Bucket,
		}, append([]activity.SessionMeta(nil), hourSessions...), hourCandidates, hourActivityUsage)
		if aggregateErr != nil {
			return nil, fmt.Errorf(
				"aggregate reporting hour %s: %w",
				hourStart.Format("2006-01-02-15"),
				aggregateErr,
			)
		}
		activity.SanitizeProjectLabels(&report, projects)
		hour, conversionErr := reportingHourFromActivity(
			hourStart, report, schemaVersion,
		)
		if conversionErr != nil {
			return nil, fmt.Errorf(
				"convert reporting hour %s: %w",
				hourStart.Format("2006-01-02-15"),
				conversionErr,
			)
		}
		reportingUsage, hourHasUsage, usageErr := reportingUsageForHour(
			hourStart, hourEnd, hourUsage, hourByID, projects,
		)
		if usageErr != nil {
			return nil, usageErr
		}
		hour.Usage = reportingUsage
		applyReportingFirstSeen(&hour.Activity.Totals, firstSeen[i])
		hour.HasData = hourHasUsage ||
			hour.Activity.Totals.AgentMinutes > 0 ||
			hour.Activity.Totals.ActiveMinutes > 0 ||
			firstSeen[i].hasAny()
		if !hour.HasData {
			hour = quietReportingHour(hourStart, schemaVersion, bucket)
		}
		if export.IsJointReportingSchema(schemaVersion) {
			hour.BucketSeconds = int(bucket / time.Second)
			hour.Joint, err = jointReportingHour(hourStart, bucket, report.JointActivity, report.BySession, hourUsage, hourByID, projects, hourReferences, projectKeys)
			if err != nil {
				return nil, err
			}
			if schemaVersion == export.ReportingTouchSchemaVersion {
				contributing := make(map[string]map[int]bool)
				mark := func(id string, ordinal int) {
					items := replies[id]
					n := sort.Search(len(items), func(n int) bool { return items[n].start > ordinal }) - 1
					if n < 0 {
						return
					}
					if contributing[id] == nil {
						contributing[id] = make(map[int]bool)
					}
					contributing[id][n] = true
				}
				for _, candidate := range candidates {
					if candidate.Start.Before(hourEnd) && candidate.End.After(hourStart) {
						mark(candidate.SessionID, candidate.StartOrdinal)
					}
				}
				for _, row := range usage {
					if at, e := parseTimestamp(row.Timestamp); e == nil && !at.Before(hourStart) && at.Before(hourEnd) {
						mark(row.SourceSessionID, int(row.MessageOrdinal))
					}
				}
				for id, sessionReplies := range replies {
					session, known := sessionByID[id]
					if !known || machine != "" && source.sessionOrigin(session, schemaVersion) != machine {
						continue
					}
					for index, reply := range sessionReplies {
						for _, touch := range reply.touches {
							if len(projectKeys) > 0 && !slices.Contains(projectKeys, touch.project) {
								continue
							}
							at, e := parseTimestamp(touch.timestamp)
							if !contributing[id][index] && (e != nil || at.Before(hourStart) || !at.Before(hourEnd)) {
								continue
							}
							entry := projects[touch.project]
							entry.ProjectKey = ""
							hour.Joint.Projects[touch.project] = entry
						}
					}
				}
			}
			restoreReportingProjectLabels(&hour, projects, groupLabels)
		}
		hours[i] = hour
	}
	return hours, nil
}

func (db *DB) reportingUsageSessionsFrom(
	ctx context.Context,
	tx *sql.Tx,
	lowerBound, upperBound string,
) ([]activity.SessionMeta, []string, error) {
	// A usage row is in range when its own timestamp is, or, when it has
	// none, its session's start is. One branch per case lets the timestamp
	// indexes seek the range instead of reading every usage row.
	lowerTime, lowerErr := time.Parse(time.RFC3339Nano, lowerBound)
	upperTime, upperErr := time.Parse(time.RFC3339Nano, upperBound)
	if err := errors.Join(lowerErr, upperErr); err != nil {
		return nil, nil, fmt.Errorf("parsing reporting usage bounds: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		WITH usage_session_ids AS (
			SELECT m.session_id
			FROM messages m INDEXED BY idx_messages_usage_timestamp
			JOIN sessions s ON s.id = m.session_id
			WHERE`+usageMessageEligibility+`
				AND m.timestamp >= ?1 AND m.timestamp <= ?2
			UNION
			SELECT m.session_id
			FROM messages m INDEXED BY idx_messages_usage_timestamp
			JOIN sessions s ON s.id = m.session_id
			WHERE`+usageMessageEligibility+`
				AND m.timestamp IS NULL
				AND s.started_at >= ?1 AND s.started_at <= ?2
			UNION
			SELECT m.session_id
			FROM messages m INDEXED BY idx_messages_usage_timestamp
			JOIN sessions s ON s.id = m.session_id
			WHERE`+usageMessageEligibility+`
				AND m.timestamp = ''
				AND s.started_at >= ?1 AND s.started_at <= ?2
			UNION
			SELECT ue.session_id
			FROM usage_events ue INDEXED BY idx_usage_events_occurred_us
			JOIN sessions s ON s.id = ue.session_id
			WHERE`+usageEventEligibility+`
				AND ue.occurred_at_us >= ?3 AND ue.occurred_at_us <= ?4
			UNION
			SELECT ue.session_id
			FROM usage_events ue INDEXED BY idx_usage_events_occurred_unparsed
			JOIN sessions s ON s.id = ue.session_id
			WHERE`+usageEventEligibility+`
				AND ue.occurred_at_us IS NULL
				AND ue.occurred_at >= ?1 AND ue.occurred_at <= ?2
			UNION
			SELECT ue.session_id
			FROM usage_events ue
			JOIN sessions s ON s.id = ue.session_id
			WHERE`+usageEventEligibility+`
				AND ue.occurred_at IS NULL
				AND s.started_at >= ?1 AND s.started_at <= ?2
		)
		SELECT
			s.id,
			COALESCE(NULLIF(s.display_name, ''), NULLIF(s.session_name, ''),
				NULLIF(s.project, ''), s.id),
			s.project,
			s.agent,
			s.machine,
			COALESCE(s.started_at, ''),
			COALESCE(s.ended_at, ''),
			s.is_automated,
			s.relationship_type = 'subagent'
		FROM sessions s
		WHERE s.id != '' AND s.id IN usage_session_ids
		ORDER BY s.id`,
		lowerBound, upperBound,
		lowerTime.UTC().UnixMicro(), upperTime.UTC().UnixMicro(),
	)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"querying reporting usage sessions: %w", err,
		)
	}
	defer rows.Close()

	sessions := []activity.SessionMeta{}
	ids := []string{}
	for rows.Next() {
		var session activity.SessionMeta
		if err := rows.Scan(
			&session.SessionID,
			&session.Title,
			&session.Project,
			&session.Agent,
			&session.Machine,
			&session.StartedAt,
			&session.EndedAt,
			&session.IsAutomated,
			&session.IsSubagent,
		); err != nil {
			return nil, nil, fmt.Errorf(
				"scanning reporting usage session: %w", err,
			)
		}
		sessions = append(sessions, session)
		ids = append(ids, session.SessionID)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf(
			"iterating reporting usage sessions: %w", err,
		)
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].SessionID < sessions[j].SessionID
	})
	sort.Strings(ids)
	return sessions, ids, nil
}

type reportingAccountRow struct {
	usage             activity.UsageRow
	account, polledAt string
	at                time.Time
	empty             bool
}

const reportingCursorHour = `(agentsview_timestamp_unix_micro(occurred_at) / 3600000000 - (agentsview_timestamp_unix_micro(occurred_at) < 0 AND agentsview_timestamp_unix_micro(occurred_at) % 3600000000 != 0)) * 3600`

const reportingCursorPollWindow = `PARTITION BY agent, account_user_id, ` + reportingCursorHour

const reportingEmptyCursorPollsQuery = `SELECT account_user_id, hour_start, polled_at FROM cursor_account_polls AS poll
		WHERE hour_start >= ? AND hour_start < ? AND NOT EXISTS (
			SELECT 1 FROM cursor_usage_events WHERE agent='cursor' AND account_user_id = poll.account_user_id AND occurred_at >= strftime('%Y-%m-%dT%H:%M:%SZ', poll.hour_start - 1, 'unixepoch') AND occurred_at < strftime('%Y-%m-%dT%H:%M:%SZ', poll.hour_start + 3601, 'unixepoch') AND ` + reportingCursorHour + ` = poll.hour_start AND account_polled_at >= poll.polled_at)`

func (db *DB) loadReportingAccountUsage(ctx context.Context, tx *sql.Tx, start, end time.Time, source *reportingExportSource) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='cursor_usage_events')`).Scan(&exists); err != nil {
		return err
	}
	if !exists || !start.Before(end) {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT occurred_at, agentsview_timestamp_unix_micro(occurred_at), COALESCE(NULLIF(model, ''), '<unknown>'), input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, charged_microdollars, dedup_key, account_user_id, account_polled_at FROM (
		SELECT *, max(account_polled_at) OVER (`+reportingCursorPollWindow+`) AS latest_poll FROM cursor_usage_events
		WHERE agent = 'cursor' AND account_user_id != '' AND account_polled_at != '' AND occurred_at >= ? AND occurred_at < ? AND agentsview_timestamp_unix_micro(occurred_at) >= ? AND agentsview_timestamp_unix_micro(occurred_at) < ?)
		AS event WHERE account_polled_at = latest_poll AND account_polled_at >= COALESCE((SELECT polled_at FROM cursor_account_polls WHERE account_user_id = event.account_user_id AND hour_start = `+reportingCursorHour+`),'')`,
		start.Add(-time.Second).UTC().Format(time.RFC3339Nano), end.Add(time.Second).UTC().Format(time.RFC3339Nano), start.UnixMicro(), end.UnixMicro())
	if err != nil {
		return fmt.Errorf("querying Cursor account usage: %w", err)
	}
	defer rows.Close()
	var result []reportingAccountRow
	for rows.Next() {
		var r reportingAccountRow
		var input, output, write, read int
		var occurredMicros int64
		if err := rows.Scan(&r.usage.Timestamp, &occurredMicros, &r.usage.Model, &input, &output, &write, &read, &r.usage.Cost, &r.usage.UsageDedupKey, &r.account, &r.polledAt); err != nil {
			return err
		}
		r.account = cursorAccountPrefix + r.account
		r.at = time.UnixMicro(occurredMicros).UTC()
		r.usage.Agent = "cursor"
		setStandaloneUsageFields(&r.usage, input, output, write, read)
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	polls, err := loadReportingCursorPolls(ctx, tx, start, end)
	if err != nil {
		return err
	}
	for _, poll := range polls {
		result = append(result, reportingAccountRow{account: cursorAccountPrefix + poll.poll.Account, polledAt: poll.poll.PolledAt, at: poll.at, empty: true})
	}
	source.accountUsage = result
	return nil
}

func (db *DB) reportingStandaloneUsageCandidatesFrom(
	ctx context.Context,
	tx *sql.Tx,
	query activity.Query, schemaVersion int, ledger *reportingExportSource,
) ([]activity.UsageRow, error) {
	var tableExists int
	err := tx.QueryRowContext(
		ctx,
		`SELECT 1 FROM sqlite_master
		 WHERE type = 'table' AND name = 'cursor_usage_events'`,
	).Scan(&tableExists)
	if errors.Is(err, sql.ErrNoRows) {
		return []activity.UsageRow{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf(
			"checking standalone reporting usage table: %w", err,
		)
	}

	if export.IsCursorReportingSchema(schemaVersion) {
		ledger.cursorPolls, err = loadReportingCursorPolls(ctx, tx, query.RangeStart, query.RangeEnd)
		if err != nil {
			return nil, err
		}
	}

	lowerBound := PaddedUTCBound(
		query.RangeStart.UTC().Format(time.RFC3339), -14,
	)
	upperBound := PaddedUTCBound(
		query.RangeEnd.UTC().Format(time.RFC3339), 14,
	)
	source := `SELECT * FROM cursor_usage_events WHERE occurred_at >= ? AND occurred_at <= ?`
	accountFilter := ""
	if schemaVersion == export.ReportingAccountSchemaVersion {
		source = `SELECT *, max(account_polled_at) OVER (` + reportingCursorPollWindow + `) AS latest_poll FROM cursor_usage_events WHERE occurred_at >= ? AND occurred_at <= ?`
		accountFilter = " WHERE NOT (agent = 'cursor' AND account_user_id != '' AND account_polled_at != '' AND account_polled_at = latest_poll AND account_polled_at >= COALESCE((SELECT polled_at FROM cursor_account_polls WHERE account_user_id = event.account_user_id AND hour_start = " + reportingCursorHour + "),''))"
	}
	ledgerColumns := ""
	if export.IsCursorReportingSchema(schemaVersion) {
		ledgerColumns = ", account_user_id, account_polled_at, conversation_id, agentsview_timestamp_unix_micro(occurred_at)"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT agent, occurred_at, COALESCE(NULLIF(model, ''), '<unknown>'),
			input_tokens, output_tokens,
			cache_write_tokens, cache_read_tokens,
			charged_microdollars, dedup_key`+ledgerColumns+`
		FROM (`+source+`) AS event`+accountFilter,
		lowerBound, upperBound,
	)
	if err != nil {
		return nil, fmt.Errorf("querying standalone reporting usage: %w", err)
	}
	defer rows.Close()

	loaded := []activity.UsageRow{}
	for rows.Next() {
		var row activity.UsageRow
		var inputTokens, outputTokens int
		var cacheCreationTokens, cacheReadTokens int
		fields := []any{&row.Agent, &row.Timestamp, &row.Model, &inputTokens, &outputTokens, &cacheCreationTokens, &cacheReadTokens, &row.Cost, &row.UsageDedupKey}
		var account, polledAt, conversationID string
		var micros sql.NullInt64
		if export.IsCursorReportingSchema(schemaVersion) {
			fields = append(fields, &account, &polledAt, &conversationID, &micros)
		}
		if err := rows.Scan(fields...); err != nil {
			return nil, fmt.Errorf("scanning standalone reporting usage: %w", err)
		}
		setStandaloneUsageFields(&row, inputTokens, outputTokens, cacheCreationTokens, cacheReadTokens)
		if export.IsCursorReportingSchema(schemaVersion) && row.Agent == "cursor" {
			if micros.Valid && micros.Int64 >= query.RangeStart.UnixMicro() && micros.Int64 < query.RangeEnd.UnixMicro() {
				at := time.UnixMicro(micros.Int64).UTC()
				ledger.cursorEvents = append(ledger.cursorEvents, reportingCursorEventRow{at: at, event: export.ReportingCursorEvent{
					At: at.Format(time.RFC3339Nano), Key: row.UsageDedupKey, Model: row.Model,
					InputTokens: int64(row.InputTokens), OutputTokens: int64(row.OutputTokens),
					CacheWriteTokens: int64(row.CacheCreationTokens), CacheReadTokens: int64(row.CacheReadTokens),
					Cost: row.Cost, Account: account, PolledAt: polledAt, ConversationID: conversationID,
				}})
			}
		}
		loaded = append(loaded, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"iterating standalone reporting usage: %w", err,
		)
	}
	return loaded, nil
}

func setStandaloneUsageFields(row *activity.UsageRow, input, output, write, read int) {
	row.InputTokens, row.OutputTokens = max(input, 0), max(output, 0)
	row.CacheCreationTokens, row.CacheReadTokens = max(write, 0), max(read, 0)
	row.MessageOrdinal, row.UsageSource = -1, row.Agent
	row.CostSource, row.Priced, row.Contributes = export.CostSourceReported, true, true
}

func sortReportingUsage(rows []activity.UsageRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		// Reporting export deliberately mirrors the SQLite BINARY ordering
		// used by GetDailyUsage's first-seen-wins survivor pass. Ordinary
		// activity reports instead sort timestamps by parsed instant.
		if a.Timestamp != b.Timestamp {
			return a.Timestamp < b.Timestamp
		}
		if a.SessionID != b.SessionID {
			return a.SessionID < b.SessionID
		}
		if a.MessageOrdinal != b.MessageOrdinal {
			return a.MessageOrdinal < b.MessageOrdinal
		}
		for _, compared := range []int{
			cmp.Compare(a.UsageSource, b.UsageSource),
			cmp.Compare(a.UsageDedupKey, b.UsageDedupKey),
			cmp.Compare(a.ClaudeMessageID, b.ClaudeMessageID),
			cmp.Compare(a.ClaudeRequestID, b.ClaudeRequestID),
			cmp.Compare(a.SourceUUID, b.SourceUUID),
			cmp.Compare(a.Model, b.Model),
			cmp.Compare(a.Agent, b.Agent),
			cmp.Compare(a.Project, b.Project),
			cmp.Compare(a.Machine, b.Machine),
			cmp.Compare(a.InputTokens, b.InputTokens),
			cmp.Compare(a.OutputTokens, b.OutputTokens),
			cmp.Compare(a.CacheCreationTokens, b.CacheCreationTokens),
			cmp.Compare(a.CacheReadTokens, b.CacheReadTokens),
			cmp.Compare(a.Cost.Microdollars, b.Cost.Microdollars),
			cmp.Compare(a.CostSource, b.CostSource),
			compareReportingMoneyPointers(a.SessionCost, b.SessionCost),
			compareReportingBool(a.Priced, b.Priced),
			compareReportingBool(a.Contributes, b.Contributes),
		} {
			if compared != 0 {
				return compared < 0
			}
		}
		return false
	})
}

func finalizeReportingUsage(
	query activity.Query,
	rows []activity.UsageRow,
	sessionByID map[string]activity.SessionMeta,
) ([]activity.UsageRow, error) {
	sortReportingUsage(rows)
	mask, attribution, webSearchRequests := activity.UsageSurvivorSelection(
		query.RangeStart, query.RangeEnd, query.EffectiveEnd, rows,
	)
	survivors := make([]activity.UsageRow, 0, len(rows))
	for i, keep := range mask {
		if keep {
			row := rows[i]
			row.SessionID = attribution[i]
			if row.CostSource == export.CostSourceComputed &&
				webSearchRequests[i] > row.WebSearchRequests {
				additionalFee, err := export.WebSearchFee(
					webSearchRequests[i] - row.WebSearchRequests)
				if err != nil {
					return nil, err
				}
				row.Cost, err = money.Add(row.Cost, additionalFee)
				if err != nil {
					return nil, err
				}
			}
			row.WebSearchRequests = webSearchRequests[i]
			row.Contributes = row.Contributes || row.WebSearchRequests > 0
			if session, ok := sessionByID[row.SessionID]; ok {
				row.Agent = session.Agent
				row.Project = session.Project
				row.Machine = session.Machine
			}
			survivors = append(survivors, row)
		}
	}
	return allocateReportingUsageCosts(survivors)
}

func compareReportingMoneyPointers(a, b *money.Money) int {
	if a == nil || b == nil {
		switch {
		case a == nil && b != nil:
			return -1
		case a != nil && b == nil:
			return 1
		default:
			return 0
		}
	}
	return cmp.Compare(a.Microdollars, b.Microdollars)
}

func compareReportingBool(a, b bool) int {
	switch {
	case !a && b:
		return -1
	case a && !b:
		return 1
	default:
		return 0
	}
}

func reportingSessionIDSet(ids []string) map[string]struct{} {
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}

func reportingActivityUsage(
	rows []activity.UsageRow,
	activityIDs map[string]struct{},
) []activity.UsageRow {
	out := make([]activity.UsageRow, 0, len(rows))
	for _, row := range rows {
		if _, ok := activityIDs[row.SessionID]; ok {
			out = append(out, row)
		}
	}
	return out
}

func mergeReportingSessions(
	activitySessions, usageSessions []activity.SessionMeta,
) []activity.SessionMeta {
	byID := make(
		map[string]activity.SessionMeta,
		len(activitySessions)+len(usageSessions),
	)
	for _, session := range usageSessions {
		byID[session.SessionID] = session
	}
	for _, session := range activitySessions {
		byID[session.SessionID] = session
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]activity.SessionMeta, 0, len(ids))
	for _, id := range ids {
		out = append(out, byID[id])
	}
	return out
}

func allocateReportingUsageCosts(
	rows []activity.UsageRow,
) ([]activity.UsageRow, error) {
	out := append([]activity.UsageRow(nil), rows...)
	type sessionCost struct {
		carrier int
		cost    money.Money
		indices map[usageCostAllocationKey][]int
	}
	sessionCosts := make(map[string]*sessionCost)
	for i := range out {
		if out[i].SessionCost != nil {
			sessionCosts[out[i].SessionID] = &sessionCost{
				carrier: i,
				cost:    *out[i].SessionCost,
				indices: make(map[usageCostAllocationKey][]int),
			}
		}
	}
	for i, row := range out {
		selected := sessionCosts[row.SessionID]
		if selected == nil {
			continue
		}
		key := usageCostAllocationKey{
			date:       LocalDate(row.Timestamp, time.UTC),
			project:    row.Project,
			agent:      row.Agent,
			machine:    row.Machine,
			model:      row.Model,
			providerID: row.ProviderID,
		}
		selected.indices[key] = append(selected.indices[key], i)
	}
	for _, selected := range sessionCosts {
		if len(selected.indices) == 0 {
			out[selected.carrier].Cost = selected.cost
			out[selected.carrier].CostSource = export.CostSourceReported
			out[selected.carrier].Priced = true
			out[selected.carrier].Contributes = true
			continue
		}
		estimated := make(
			map[usageCostAllocationKey]money.Money,
			len(selected.indices),
		)
		for key, indices := range selected.indices {
			for _, index := range indices {
				cost, err := money.Add(estimated[key], rows[index].Cost)
				if err != nil {
					return nil, fmt.Errorf(
						"summing reporting allocation weights: %w", err,
					)
				}
				estimated[key] = cost
			}
		}
		keyCosts := allocateUsageCostByKey(selected.cost, estimated)
		for key, indices := range selected.indices {
			weights := make([]money.Money, len(indices))
			for i, index := range indices {
				weights[i] = rows[index].Cost
			}
			costs := export.AllocateCostByWeight(keyCosts[key], weights)
			for i, index := range indices {
				out[index].Cost = costs[i]
				out[index].CostSource = export.CostSourceReported
				out[index].CostAllocated = true
				out[index].Priced = true
				out[index].Contributes = true
			}
		}
	}
	for i := range out {
		out[i].SessionCost = nil
	}
	return out, nil
}

type reportingFirstSeenCounts struct {
	sessions            int
	automatedSessions   int
	subagentSessions    int
	interactiveSessions int
	untimedSessions     int
	projects            int
	models              int
}

func (c reportingFirstSeenCounts) hasAny() bool {
	return c.sessions != 0 || c.projects != 0 || c.models != 0
}

func buildReportingFirstSeen(
	start, end time.Time,
	gapCap time.Duration,
	sessions []activity.SessionMeta,
	createdAt map[string]time.Time,
	events []activity.ActivityEvent,
	usage []activity.UsageRow,
	groupLabels map[string]string,
) map[int]reportingFirstSeenCounts {
	sessionFirst := make(map[string]time.Time, len(sessions))
	timed := make(map[string]bool, len(sessions))
	eventsBySession := make(map[string][]activity.ActivityEvent)
	for _, event := range events {
		eventsBySession[event.SessionID] = append(
			eventsBySession[event.SessionID],
			event,
		)
	}
	for sessionID, sessionEvents := range eventsBySession {
		for i := 1; i < len(sessionEvents); i++ {
			previous, previousErr := parseTimestamp(sessionEvents[i-1].Timestamp)
			current, currentErr := parseTimestamp(sessionEvents[i].Timestamp)
			if previousErr != nil || currentErr != nil {
				continue
			}
			intervalStart, _, ok := activity.EffectiveIntervalBounds(
				previous.UTC(), current.UTC(), start, end, gapCap,
			)
			if ok {
				setEarlierReportingTime(sessionFirst, sessionID, intervalStart)
				timed[sessionID] = true
			}
		}
	}

	usageFirst := make(map[string]time.Time, len(sessions))
	for _, row := range usage {
		at, err := parseTimestamp(row.Timestamp)
		if err == nil && !at.Before(start) && at.Before(end) {
			setEarlierReportingTime(usageFirst, row.SessionID, at.UTC())
		}
	}
	for sessionID, at := range usageFirst {
		if _, ok := sessionFirst[sessionID]; !ok {
			sessionFirst[sessionID] = at
		}
	}

	eventFirst := make(map[string]time.Time, len(sessions))
	for _, event := range events {
		at, err := parseTimestamp(event.Timestamp)
		if err == nil && !at.Before(start) && at.Before(end) {
			setEarlierReportingTime(eventFirst, event.SessionID, at.UTC())
		}
	}
	for sessionID, at := range eventFirst {
		if _, ok := sessionFirst[sessionID]; !ok {
			sessionFirst[sessionID] = at
		}
	}

	for _, session := range sessions {
		if _, ok := sessionFirst[session.SessionID]; ok {
			continue
		}
		if at, err := parseTimestamp(session.StartedAt); err == nil {
			if at = at.UTC(); !at.Before(start) && at.Before(end) {
				sessionFirst[session.SessionID] = at
				continue
			}
		}
		if at, ok := createdAt[session.SessionID]; ok {
			if at = at.UTC(); !at.Before(start) && at.Before(end) {
				sessionFirst[session.SessionID] = at
			}
		}
	}

	projectFirst := map[string]time.Time{}
	modelFirst := map[string]time.Time{}
	sessionByID := make(map[string]activity.SessionMeta, len(sessions))
	for _, session := range sessions {
		sessionByID[session.SessionID] = session
		// Identity groups split a project; count the project, not each group.
		project := session.Project
		if label, grouped := groupLabels[project]; grouped {
			project = label
		}
		if at, ok := sessionFirst[session.SessionID]; ok && project != "" {
			setEarlierReportingTime(projectFirst, project, at)
		}
	}
	for _, event := range events {
		if event.Model == "" {
			continue
		}
		if at, err := parseTimestamp(event.Timestamp); err == nil &&
			!at.Before(start) && at.Before(end) {
			setEarlierReportingTime(modelFirst, event.Model, at.UTC())
		}
	}
	for _, row := range usage {
		if row.Model == "" {
			continue
		}
		if at, err := parseTimestamp(row.Timestamp); err == nil &&
			!at.Before(start) && at.Before(end) {
			setEarlierReportingTime(modelFirst, row.Model, at.UTC())
		}
	}

	counts := make(map[int]reportingFirstSeenCounts, 24)
	for sessionID, at := range sessionFirst {
		index, ok := reportingHourIndex(start, end, at)
		if !ok {
			continue
		}
		count := counts[index]
		count.sessions++
		if sessionByID[sessionID].IsSubagent {
			count.subagentSessions++
		} else if sessionByID[sessionID].IsAutomated {
			count.automatedSessions++
		} else {
			count.interactiveSessions++
		}
		if !timed[sessionID] {
			count.untimedSessions++
		}
		counts[index] = count
	}
	for _, at := range projectFirst {
		if index, ok := reportingHourIndex(start, end, at); ok {
			count := counts[index]
			count.projects++
			counts[index] = count
		}
	}
	for _, at := range modelFirst {
		if index, ok := reportingHourIndex(start, end, at); ok {
			count := counts[index]
			count.models++
			counts[index] = count
		}
	}
	return counts
}

func setEarlierReportingTime(values map[string]time.Time, key string, at time.Time) {
	if current, ok := values[key]; !ok || at.Before(current) {
		values[key] = at
	}
}

func reportingHourIndex(start, end, at time.Time) (int, bool) {
	if at.Before(start) || !at.Before(end) {
		return 0, false
	}
	return int(at.Sub(start) / time.Hour), true
}

func applyReportingFirstSeen(
	totals *export.ReportingActivityTotals, counts reportingFirstSeenCounts,
) {
	totals.NewSessions = counts.sessions
	totals.NewAutomatedSessions = counts.automatedSessions
	totals.NewSubagentSessions = counts.subagentSessions
	totals.NewInteractiveSessions = counts.interactiveSessions
	totals.NewUntimedSessions = counts.untimedSessions
	totals.NewProjects = counts.projects
	totals.NewModels = counts.models
}

func reportingHourFromActivity(
	start time.Time, report activity.Report, schemaVersion int,
) (export.ReportingHour, error) {
	totalAgentMinutes, err := reportingDerivedAgentMinutes(
		"activity totals",
		report.Totals.AgentMinutes,
		report.Totals.AutomatedAgentMinutes,
		report.Totals.InteractiveAgentMinutes,
		report.Totals.SubagentAgentMinutes,
	)
	if err != nil {
		return export.ReportingHour{}, err
	}
	byModel, err := reportingActivityBreakdowns("model", report.ByModel)
	if err != nil {
		return export.ReportingHour{}, err
	}
	byAgent, err := reportingActivityBreakdowns("agent", report.ByAgent)
	if err != nil {
		return export.ReportingHour{}, err
	}
	byProject, err := reportingActivityProjectBreakdowns(report.ByProject)
	if err != nil {
		return export.ReportingHour{}, err
	}
	buckets := make([]export.ReportingActivityBucket, len(report.Buckets))
	for i, bucket := range report.Buckets {
		buckets[i] = export.ReportingActivityBucket{
			Start:                bucket.Start,
			AgentMinutes:         bucket.AgentMinutes,
			MaxAgents:            bucket.MaxAgents,
			MaxInteractiveAgents: bucket.MaxInteractiveAgents,
			MaxSubagentAgents:    bucket.MaxSubagentAgents,
			MaxAutomatedAgents:   bucket.MaxAutomatedAgents,
			OutputTokens:         int64(bucket.OutputTokens),
			Cost:                 bucket.Cost,
			AutomatedAtPeak:      bucket.AutomatedAtPeak,
			SubagentAtPeak:       bucket.SubagentAtPeak,
			InteractiveAtPeak:    bucket.InteractiveAtPeak,
		}
	}
	return export.ReportingHour{
		SchemaVersion: schemaVersion,
		Period:        start.Format("2006-01-02-15"),
		Activity: export.ReportingActivity{
			Totals: export.ReportingActivityTotals{
				ActiveMinutes:           report.Totals.ActiveMinutes,
				IdleMinutes:             report.Totals.IdleMinutes,
				AgentMinutes:            totalAgentMinutes,
				AutomatedAgentMinutes:   report.Totals.AutomatedAgentMinutes,
				SubagentAgentMinutes:    report.Totals.SubagentAgentMinutes,
				InteractiveAgentMinutes: report.Totals.InteractiveAgentMinutes,
				OutputTokens:            int64(report.Totals.OutputTokens),
				Cost:                    report.Totals.Cost,
				AutomatedCost:           report.Totals.AutomatedCost,
				SubagentCost:            report.Totals.SubagentCost,
				InteractiveCost:         report.Totals.InteractiveCost,
			},
			Peak:            export.ReportingActivityPeak(report.Peak),
			InteractivePeak: export.ReportingActivityPeak(report.InteractivePeak),
			SubagentPeak:    export.ReportingActivityPeak(report.SubagentPeak),
			AutomatedPeak:   export.ReportingActivityPeak(report.AutomatedPeak),
			Buckets:         buckets,
			ByModel:         byModel,
			ByAgent:         byAgent,
			ByProject:       byProject,
		},
	}, nil
}

const reportingMinuteToleranceFactor = 1e-9

func reportingDerivedAgentMinutes(
	field string,
	original, automated, interactive, subagent float64,
) (float64, error) {
	if math.IsNaN(original) || math.IsInf(original, 0) || original < 0 {
		return 0, fmt.Errorf("%s agent minutes total is invalid", field)
	}
	if math.IsNaN(automated) || math.IsInf(automated, 0) || automated < 0 {
		return 0, fmt.Errorf(
			"%s automated agent minutes is invalid", field,
		)
	}
	if math.IsNaN(interactive) || math.IsInf(interactive, 0) ||
		interactive < 0 {
		return 0, fmt.Errorf(
			"%s interactive agent minutes is invalid", field,
		)
	}
	if math.IsNaN(subagent) || math.IsInf(subagent, 0) || subagent < 0 {
		return 0, fmt.Errorf("%s subagent agent minutes is invalid", field)
	}
	derived := automated + interactive + subagent
	if math.IsNaN(derived) || math.IsInf(derived, 0) {
		return 0, fmt.Errorf("%s derived agent minutes is invalid", field)
	}
	scale := math.Max(1, math.Max(math.Abs(original), math.Abs(derived)))
	tolerance := reportingMinuteToleranceFactor * scale
	if math.Abs(original-derived) > tolerance {
		return 0, fmt.Errorf(
			"%s agent minutes do not match components", field,
		)
	}
	return derived, nil
}

func reportingActivityBreakdowns(
	scope string,
	rows []activity.KeyMinutes,
) ([]export.ReportingActivityBreakdown, error) {
	out := make([]export.ReportingActivityBreakdown, 0, len(rows))
	for _, row := range rows {
		agentMinutes, err := reportingDerivedAgentMinutes(
			fmt.Sprintf("activity %s %q", scope, row.Key),
			row.AgentMinutes,
			row.AutomatedAgentMinutes,
			row.InteractiveAgentMinutes,
			row.SubagentAgentMinutes,
		)
		if err != nil {
			return nil, err
		}
		out = append(out, export.ReportingActivityBreakdown{
			Key:                     row.Key,
			AgentMinutes:            agentMinutes,
			AutomatedAgentMinutes:   row.AutomatedAgentMinutes,
			SubagentAgentMinutes:    row.SubagentAgentMinutes,
			InteractiveAgentMinutes: row.InteractiveAgentMinutes,
			Cost:                    row.Cost,
			AutomatedCost:           row.AutomatedCost,
			SubagentCost:            row.SubagentCost,
			InteractiveCost:         row.InteractiveCost,
		})
	}
	return out, nil
}

func reportingActivityProjectBreakdowns(
	rows []activity.KeyMinutes,
) ([]export.ReportingActivityProjectBreakdown, error) {
	out := make([]export.ReportingActivityProjectBreakdown, 0, len(rows))
	for _, row := range rows {
		agentMinutes, err := reportingDerivedAgentMinutes(
			fmt.Sprintf("activity project %q", row.Key),
			row.AgentMinutes,
			row.AutomatedAgentMinutes,
			row.InteractiveAgentMinutes,
			row.SubagentAgentMinutes,
		)
		if err != nil {
			return nil, err
		}
		out = append(out, export.ReportingActivityProjectBreakdown{
			Project:                 row.Key,
			ProjectKey:              row.ProjectKey,
			AgentMinutes:            agentMinutes,
			AutomatedAgentMinutes:   row.AutomatedAgentMinutes,
			SubagentAgentMinutes:    row.SubagentAgentMinutes,
			InteractiveAgentMinutes: row.InteractiveAgentMinutes,
			Cost:                    row.Cost,
			AutomatedCost:           row.AutomatedCost,
			SubagentCost:            row.SubagentCost,
			InteractiveCost:         row.InteractiveCost,
		})
	}
	return out, nil
}

type reportingUsageAccum struct {
	inputTokens         int64
	outputTokens        int64
	cacheCreationTokens int64
	cacheReadTokens     int64
	cost                money.Money
}

func (a *reportingUsageAccum) add(row activity.UsageRow) error {
	a.inputTokens += int64(row.InputTokens)
	a.outputTokens += int64(row.OutputTokens)
	a.cacheCreationTokens += int64(row.CacheCreationTokens)
	a.cacheReadTokens += int64(row.CacheReadTokens)
	cost, err := money.Add(a.cost, row.Cost)
	if err != nil {
		return err
	}
	a.cost = cost
	return nil
}

func reportingUsageForHour(
	start, end time.Time,
	rows []activity.UsageRow,
	sessionByID map[string]activity.SessionMeta,
	projects map[string]export.ProjectMapEntry,
) (export.ReportingUsage, bool, error) {
	var totals reportingUsageAccum
	byModel := map[string]*reportingUsageAccum{}
	byAgent := map[string]*reportingUsageAccum{}
	byProject := map[string]*reportingUsageAccum{}
	hasRows := false
	for _, row := range rows {
		at, err := parseTimestamp(row.Timestamp)
		if err != nil || at.Before(start) || !at.Before(end) {
			continue
		}
		hasRows = true
		if err := totals.add(row); err != nil {
			return export.ReportingUsage{}, false,
				fmt.Errorf("summing reporting usage total: %w", err)
		}
		session := sessionByID[row.SessionID]
		agent := row.Agent
		if agent == "" {
			agent = session.Agent
		}
		for _, keyed := range []struct {
			key    string
			target map[string]*reportingUsageAccum
		}{
			{key: row.Model, target: byModel},
			{key: agent, target: byAgent},
			{key: session.Project, target: byProject},
		} {
			if err := addReportingUsageBreakdown(
				keyed.target, keyed.key, row,
			); err != nil {
				return export.ReportingUsage{}, false, err
			}
		}
	}
	return export.ReportingUsage{
		Totals: export.ReportingUsageTotals{
			InputTokens:         totals.inputTokens,
			OutputTokens:        totals.outputTokens,
			CacheCreationTokens: totals.cacheCreationTokens,
			CacheReadTokens:     totals.cacheReadTokens,
			Cost:                totals.cost,
		},
		ByModel:   reportingUsageBreakdowns(byModel),
		ByAgent:   reportingUsageBreakdowns(byAgent),
		ByProject: reportingUsageProjectBreakdowns(byProject, projects),
	}, hasRows, nil
}

func addReportingUsageBreakdown(
	target map[string]*reportingUsageAccum,
	key string,
	row activity.UsageRow,
) error {
	if key == "" {
		return nil
	}
	accum := target[key]
	if accum == nil {
		accum = &reportingUsageAccum{}
		target[key] = accum
	}
	if err := accum.add(row); err != nil {
		return fmt.Errorf("summing reporting usage breakdown: %w", err)
	}
	return nil
}

func reportingUsageBreakdowns(
	values map[string]*reportingUsageAccum,
) []export.ReportingUsageBreakdown {
	keys := SortedKeys(values)
	out := make([]export.ReportingUsageBreakdown, 0, len(keys))
	for _, key := range keys {
		value := values[key]
		if value == nil {
			continue
		}
		out = append(out, export.ReportingUsageBreakdown{
			Key:                 key,
			InputTokens:         value.inputTokens,
			OutputTokens:        value.outputTokens,
			CacheCreationTokens: value.cacheCreationTokens,
			CacheReadTokens:     value.cacheReadTokens,
			Cost:                value.cost,
		})
	}
	return out
}

func reportingUsageProjectBreakdowns(
	values map[string]*reportingUsageAccum,
	projects map[string]export.ProjectMapEntry,
) []export.ReportingUsageProjectBreakdown {
	keys := SortedKeys(values)
	out := make([]export.ReportingUsageProjectBreakdown, 0, len(keys))
	for _, project := range keys {
		value := values[project]
		if value == nil {
			continue
		}
		out = append(out, export.ReportingUsageProjectBreakdown{
			Project:             export.SafeProjectDisplayLabel(project),
			ProjectKey:          export.ProjectKeyForEntry(projects[project]),
			InputTokens:         value.inputTokens,
			OutputTokens:        value.outputTokens,
			CacheCreationTokens: value.cacheCreationTokens,
			CacheReadTokens:     value.cacheReadTokens,
			Cost:                value.cost,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ProjectKey != out[j].ProjectKey {
			return out[i].ProjectKey < out[j].ProjectKey
		}
		return out[i].Project < out[j].Project
	})
	return out
}

// SortedKeys returns the map keys sorted; never nil so JSON renders "[]"
// rather than "null".
func SortedKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func resolveReportingExportRange(
	opts ReportingExportOptions,
) (date, now time.Time, hourCount int, complete bool, err error) {
	date = opts.Date
	_, offset := date.Zone()
	if offset != 0 ||
		date.Hour() != 0 ||
		date.Minute() != 0 ||
		date.Second() != 0 ||
		date.Nanosecond() != 0 {
		err = errors.New("reporting date must be UTC midnight")
		return
	}
	date = date.UTC()

	now = opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	closedThrough := now.Truncate(time.Hour)
	if date.After(closedThrough) {
		err = errors.New("reporting date is in the future")
		return
	}

	dayEnd := date.Add(24 * time.Hour)
	if !closedThrough.Before(dayEnd) {
		return date, now, 24, true, nil
	}
	hourCount = int(closedThrough.Sub(date) / time.Hour)
	if hourCount < 0 {
		err = errors.New("reporting date is in the future")
	}
	return
}

func quietReportingHour(start time.Time, schemaVersion int, duration time.Duration) export.ReportingHour {
	buckets := make([]export.ReportingActivityBucket, int(time.Hour/duration))
	for i := range buckets {
		buckets[i].Start = start.Add(time.Duration(i) * duration).
			Format(time.RFC3339)
	}
	return export.ReportingHour{
		SchemaVersion: schemaVersion,
		Period:        start.Format("2006-01-02-15"),
		Activity: export.ReportingActivity{
			Buckets: buckets,
		},
	}
}

// scopeTouchReporting keeps only sessions that can charge a selected project:
// those that start in one or touch one. Replies are attributed afterward.
func scopeTouchReporting(
	sessions []activity.SessionMeta, events []activity.ActivityEvent, usage []activity.UsageRow,
	sessionByID map[string]activity.SessionMeta, replies reportingReplies, projectKeys []string,
) ([]activity.SessionMeta, []string, []activity.ActivityEvent, []activity.UsageRow) {
	relevant := func(id string) bool {
		if slices.Contains(projectKeys, sessionByID[id].Project) {
			return true
		}
		for _, reply := range replies[id] {
			for _, touch := range reply.touches {
				if slices.Contains(projectKeys, touch.project) {
					return true
				}
			}
		}
		return false
	}
	keep := make(map[string]bool, len(sessionByID))
	for id := range sessionByID {
		keep[id] = relevant(id)
	}
	sessions = slices.DeleteFunc(slices.Clone(sessions), func(s activity.SessionMeta) bool { return !keep[s.SessionID] })
	ids := make([]string, 0, len(sessions))
	for _, session := range sessions {
		ids = append(ids, session.SessionID)
	}
	events = slices.DeleteFunc(slices.Clone(events), func(e activity.ActivityEvent) bool { return !keep[e.SessionID] })
	usage = slices.DeleteFunc(slices.Clone(usage), func(u activity.UsageRow) bool { return !keep[u.SessionID] })
	return sessions, ids, events, usage
}
