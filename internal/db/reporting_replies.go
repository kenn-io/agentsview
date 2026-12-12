package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/export"
)

type reportingTouch struct {
	ordinal   int
	timestamp string
	reference export.ProjectReference
	project   string
	readOnly  bool
}

type reportingReply struct {
	start, end      int
	sessionResolved bool
	touches         []reportingTouch
}

type reportingReplies map[string][]reportingReply

// reportingReplyCandidates keeps whole sessions when any touch or fallback
// project may match the requested keys, preserving last-touch attribution.
func reportingReplyCandidates(ctx context.Context, tx *sql.Tx, sessions []activity.SessionMeta, references map[string]export.ProjectReference, observations []export.ProjectIdentityObservation, scope export.IdentityScope, localKeys map[string]string, selected []string, usage []activityReportUsageCandidate) ([]activity.SessionMeta, error) {
	if len(selected) == 0 {
		return sessions, nil
	}
	identities := make([]string, 0, len(selected))
	selectedSet := make(map[string]bool, len(selected))
	for _, key := range selected {
		selectedSet[key] = true
		_, identity, ok := strings.Cut(key, "/resolved/")
		if !ok {
			_, identity, ok = strings.Cut(key, "/ambiguous/")
		}
		if !ok || !strings.HasPrefix(identity, "p1:sha256:") {
			return sessions, nil
		}
		identities = append(identities, identity)
	}
	byID := make(map[string]activity.SessionMeta, len(sessions))
	for _, session := range sessions {
		byID[session.SessionID] = session
	}
	projects := export.BuildProjectsMapWithScope(activity.ProjectLabels(sessions), observations, scope)
	partitionTouchReportingProjects(byID, projects, references, nil, nil, scope, localKeys)
	include := make(map[string]bool)
	ids := make([]string, 0, len(sessions))
	for _, session := range sessions {
		ids = append(ids, session.SessionID)
		if selectedSet[byID[session.SessionID].Project] {
			include[session.SessionID] = true
		}
	}
	wanted, err := json.Marshal(identities)
	if err != nil {
		return nil, err
	}
	err = queryChunked(ids, func(chunk []string) error {
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT t.session_id FROM tool_calls t, json_each(t.repository_touches) touch WHERE t.session_id IN (SELECT value FROM json_each(?)) AND t.repository_touches IS NOT NULL AND json_extract(touch.value,'$.identity.key') IN (SELECT value FROM json_each(?))`, string(encoded), string(wanted))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			include[id] = true
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	includeReportingUsagePeers(include, usage)
	return slices.DeleteFunc(slices.Clone(sessions), func(session activity.SessionMeta) bool { return !include[session.SessionID] }), nil
}

func includeReportingUsagePeers(include map[string]bool, usage []activityReportUsageCandidate) {
	type snapshot struct{ message, request string }
	keys := map[snapshot]bool{}
	for _, candidate := range usage {
		row := candidate.scan
		if include[row.sessionID] && row.claudeMessageID != "" {
			keys[snapshot{row.claudeMessageID, row.claudeRequestID}] = true
		}
	}
	for _, candidate := range usage {
		row := candidate.scan
		if row.claudeMessageID != "" && keys[snapshot{row.claudeMessageID, row.claudeRequestID}] {
			include[row.sessionID] = true
		}
	}
}

// loadReportingReplies reads complete sessions so a reply spanning the report
// boundary keeps all of its touches.
func loadReportingReplies(ctx context.Context, tx *sql.Tx, sessions []activity.SessionMeta) (reportingReplies, error) {
	result := make(reportingReplies, len(sessions))
	ids := make([]string, 0, len(sessions))
	for _, session := range sessions {
		ids = append(ids, session.SessionID)
		result[session.SessionID] = []reportingReply{{start: 0, end: math.MaxInt}}
	}
	err := queryChunked(ids, func(chunk []string) error {
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT session_id,ordinal FROM messages WHERE session_id IN (SELECT value FROM json_each(?)) AND role='user' AND is_system=0 AND COALESCE(source_subtype,'') <> 'tool_result' ORDER BY session_id,ordinal`, string(encoded))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var ordinal int
			if err := rows.Scan(&id, &ordinal); err != nil {
				rows.Close()
				return err
			}
			result[id] = appendReportingReply(result[id], ordinal)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, `SELECT t.session_id,m.ordinal,COALESCE(m.timestamp,''),t.category,t.tool_name,t.repository_touches FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id IN (SELECT value FROM json_each(?)) AND t.repository_touches IS NOT NULL ORDER BY `+repositoryTouchOrderSQL("t"), string(encoded))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, category, toolName, raw string
			var touch reportingTouch
			if err := rows.Scan(&id, &touch.ordinal, &touch.timestamp, &category, &toolName, &raw); err != nil {
				rows.Close()
				return err
			}
			references, err := decodeRepositoryTouches(raw)
			if err != nil {
				rows.Close()
				return fmt.Errorf("decode repository touch: %w", err)
			}
			replies := result[id]
			i := sort.Search(len(replies), func(i int) bool { return replies[i].start > touch.ordinal }) - 1
			if i < 0 {
				continue
			}
			callReadOnly := IsReadOnlyRepositoryTouchCall(category, toolName)
			for _, ref := range references {
				touch.reference = ref
				touch.readOnly = callReadOnly || ref.ReadOnly
				replies[i].touches = append(replies[i].touches, touch)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		return rows.Close()
	})
	return result, err
}

func appendReportingReply(replies []reportingReply, ordinal int) []reportingReply {
	if len(replies) > 0 {
		last := &replies[len(replies)-1]
		if last.start == ordinal {
			return replies
		}
		last.end = ordinal
	}
	return append(replies, reportingReply{start: ordinal, end: math.MaxInt})
}

// attributedProject returns the project charged by a reply's touches.
// Non-read-only touches take precedence over read-only lookups; read-only
// touches attribute a reply only when the session does not belong to a
// resolved repository.
func (reply reportingReply) attributedProject() (string, bool) {
	for _, touch := range slices.Backward(reply.touches) {
		if !touch.readOnly {
			return touch.project, true
		}
	}
	if reply.sessionResolved || len(reply.touches) == 0 {
		return "", false
	}
	return reply.touches[len(reply.touches)-1].project, true
}

func (r reportingReplies) project(sessionID string, ordinal int, fallback string) string {
	replies := r[sessionID]
	if replies == nil {
		return fallback
	}
	i := sort.Search(len(replies), func(i int) bool { return replies[i].start > ordinal }) - 1
	if i < 0 || ordinal >= replies[i].end {
		return fallback
	}
	if project, ok := replies[i].attributedProject(); ok {
		return project
	}
	return fallback
}

func reportingLocalProjectKeys(observations []export.ProjectIdentityObservation, scope export.IdentityScope) map[string]string {
	byName, byIdentity := map[string]map[string]bool{}, map[string]map[string]bool{}
	for _, obs := range observations {
		if obs.SourceArchiveID != "" && obs.SourceArchiveID != scope.ArchiveID {
			continue
		}
		ref := export.ResolveProjectReferenceFromObservation(obs, scope)
		if byName[ref.ProjectKey] == nil {
			byName[ref.ProjectKey] = map[string]bool{}
		}
		identity := ""
		if ref.Resolution == export.ProjectResolutionResolved && ref.Identity != nil {
			identity = ref.Identity.Key
		}
		byName[ref.ProjectKey][identity] = true
		if identity != "" {
			if byIdentity[identity] == nil {
				byIdentity[identity] = map[string]bool{}
			}
			byIdentity[identity][ref.ProjectKey] = true
		}
	}
	result := map[string]string{}
	for identity, names := range byIdentity {
		for name := range names {
			if len(names) == 1 && len(byName[name]) == 1 {
				result[identity] = name
			}
		}
	}
	return result
}

func partitionTouchReportingProjects(sessions map[string]activity.SessionMeta, projects map[string]export.ProjectMapEntry, references map[string]export.ProjectReference, repoRootKeys map[string]string, replies reportingReplies, scope export.IdentityScope, localKeys map[string]string) (map[string]export.ProjectMapEntry, map[string]export.ProjectReference, map[string]string, reportingReplies) {
	projects, references = maps.Clone(projects), maps.Clone(references)
	replies = reconcileTouchSessionReferences(sessions, projects, references, repoRootKeys, replies, scope)
	local := export.BuildProjectsMapWithScope([]string{export.LocalRepositoryLabel}, nil, scope)[export.LocalRepositoryLabel]
	projects[export.LocalRepositoryLabel] = local
	for id, session := range sessions {
		ref := references[id]
		if ref.Identity == nil || ref.Identity.Kind != export.ProjectKindMachineRoot {
			continue
		}
		session.Project = export.LocalRepositoryLabel
		if key := localKeys[ref.Identity.Key]; key != "" && key == ref.ProjectKey {
			session.Project = key
			projects[key] = export.ProjectMapEntry{ProjectKey: key}
		}
		sessions[id] = session
		ref.ProjectKey = projects[session.Project].ProjectKey
		references[id] = ref
	}
	projects, references, labels := partitionReportingProjects(sessions, projects, references)
	for id, session := range sessions {
		ref := references[id]
		if ref.Identity != nil {
			if ref.Identity.Kind == export.ProjectKindMachineRoot {
				labels[session.Project] = ref.Identity.Key
				entry := projects[session.Project]
				entry.DisplayLabel = export.LocalRepositoryLabel
				projects[session.Project] = entry
			}
			continue
		}
		if labels[session.Project] == "" || ref.Resolution != export.ProjectResolutionAmbiguous {
			continue
		}
		entry := projects[session.Project]
		entry.DisplayLabel = export.LocalRepositoryLabel
		projects[session.Project] = entry
	}
	return projects, references, labels, replies.partitionTouches(scope, projects, labels, localKeys, references)
}

// reconcileTouchSessionReferences keeps a session's fallback project reference
// and earlier resolved touches aligned with strictly newer resolved git_remote
// touches on the same checkout root, without overwriting later ambiguous or
// remote-less observations.
func reconcileTouchSessionReferences(
	sessions map[string]activity.SessionMeta,
	projects map[string]export.ProjectMapEntry,
	references map[string]export.ProjectReference,
	repoRootKeys map[string]string,
	replies reportingReplies,
	scope export.IdentityScope,
) reportingReplies {
	if len(replies) == 0 {
		return replies
	}
	clonedReplies := false
	for _, id := range SortedKeys(sessions) {
		sessionReplies := replies[id]
		if len(sessionReplies) == 0 {
			continue
		}
		session := sessions[id]
		ref := references[id]
		worktreeRootKey := ""
		if ref.Identity != nil {
			worktreeRootKey = ref.Identity.RootKey
		}
		repoRootKey := repoRootKeys[id]
		canonicalRoot := func(rootKey string) string {
			if worktreeRootKey != "" && repoRootKey != "" &&
				(rootKey == worktreeRootKey || rootKey == repoRootKey) {
				return repoRootKey
			}
			return rootKey
		}

		// Single backward pass: upgrade earlier resolved touches to the newest
		// resolved git_remote touch on the same checkout root, while tracking
		// whether the latest observation on each root is a resolved git_remote.
		newerResolved := map[string]export.ProjectReference{}
		latestByRoot := map[string]export.ProjectReference{}
		blockedFallback := map[string]bool{}
		hasAttributingTouch := map[string]bool{}
		var updatedReplies []reportingReply
		for i := len(sessionReplies) - 1; i >= 0; i-- {
			touches := sessionReplies[i].touches
			var updatedTouches []reportingTouch
			for j := len(touches) - 1; j >= 0; j-- {
				touchRef := touches[j].reference
				if touchRef.Identity == nil || touchRef.Identity.RootKey == "" {
					continue
				}
				rootKey := canonicalRoot(touchRef.Identity.RootKey)
				isResolvedRemote := touchRef.Resolution == export.ProjectResolutionResolved &&
					touchRef.Identity.Kind == export.ProjectKindGitRemote
				if !isResolvedRemote {
					if _, hasLatest := latestByRoot[rootKey]; !hasLatest {
						blockedFallback[rootKey] = true
					}
				}
				if touchRef.Resolution != export.ProjectResolutionResolved ||
					(touchRef.Identity.Kind != export.ProjectKindMachineRoot && touchRef.Identity.Kind != export.ProjectKindGitRemote) {
					continue
				}
				if newer, ok := newerResolved[rootKey]; ok && touchNeedsReconcile(touchRef, newer) {
					if updatedReplies == nil {
						updatedReplies = slices.Clone(sessionReplies)
					}
					if updatedTouches == nil {
						updatedTouches = slices.Clone(touches)
					}
					reconciled := withTouchRootKey(newer, touchRef.Identity.RootKey)
					reconciled.ReadOnly = touchRef.ReadOnly
					updatedTouches[j].reference = reconciled
				}
				if isResolvedRemote {
					if !touches[j].readOnly {
						hasAttributingTouch[rootKey] = true
					}
					if _, ok := newerResolved[rootKey]; !ok {
						newerResolved[rootKey] = touchRef
					}
					if !blockedFallback[rootKey] {
						if _, ok := latestByRoot[rootKey]; !ok {
							latestByRoot[rootKey] = touchRef
						}
					}
				}
			}
			if updatedTouches != nil && updatedReplies != nil {
				updatedReplies[i].touches = updatedTouches
			}
		}
		if updatedReplies != nil {
			if !clonedReplies {
				replies = maps.Clone(replies)
				clonedReplies = true
			}
			replies[id] = updatedReplies
		}
		if len(latestByRoot) == 0 || ref.ProjectKey != export.ProjectKeyForEntry(projects[session.Project]) {
			continue
		}

		latest, matched := latestByRoot[canonicalRoot(worktreeRootKey)]
		if !matched && repoRootKey != "" {
			latest, matched = latestByRoot[canonicalRoot(repoRootKey)]
		}
		if !matched {
			continue
		}
		label := latest.DisplayLabel
		if label == "" {
			label = session.Project
		}
		if ref.Resolution == export.ProjectResolutionResolved &&
			ref.Identity != nil && ref.Identity.Kind == export.ProjectKindGitRemote &&
			ref.Identity.Key == latest.Identity.Key &&
			(export.SafeProjectDisplayLabel(session.Project) == export.SafeProjectDisplayLabel(label) ||
				!hasAttributingTouch[canonicalRoot(latest.Identity.RootKey)]) {
			continue
		}
		if _, exists := projects[label]; !exists {
			projects[label] = export.BuildProjectsMapWithScope([]string{label}, nil, scope)[label]
		}
		session.Project = label
		sessions[id] = session
		updated := withTouchRootKey(latest, worktreeRootKey)
		updated.ProjectKey = export.ProjectKeyForEntry(projects[label])
		references[id] = updated
	}
	return replies
}

func withTouchRootKey(ref export.ProjectReference, rootKey string) export.ProjectReference {
	if rootKey != "" && ref.Identity != nil {
		identity := *ref.Identity
		identity.RootKey = rootKey
		ref.Identity = &identity
	}
	return ref
}

func touchNeedsReconcile(cur, latest export.ProjectReference) bool {
	return cur.Resolution != latest.Resolution ||
		cur.Identity.Kind != latest.Identity.Kind ||
		cur.Identity.Key != latest.Identity.Key ||
		cur.DisplayLabel != latest.DisplayLabel
}

// partitionTouches gives observations the same group keys as session projects.
func (r reportingReplies) partitionTouches(scope export.IdentityScope, projects map[string]export.ProjectMapEntry, labels map[string]string, localKeys map[string]string, references map[string]export.ProjectReference) reportingReplies {
	result := make(reportingReplies, len(r))
	cache := map[partitionTouchKey]touchPartition{}
	for _, id := range SortedKeys(r) {
		local := map[string]export.ProjectMapEntry{}
		ref := references[id]
		sessionResolved := ref.Resolution == export.ProjectResolutionResolved && ref.Identity != nil
		result[id] = partitionSessionTouches(r[id], sessionResolved, scope, local, labels, cache, localKeys)
		for key, entry := range local {
			projects[key] = mergeTouchEntry(projects[key], entry)
		}
	}
	return result
}

func partitionSessionTouches(replies []reportingReply, sessionResolved bool, scope export.IdentityScope, projects map[string]export.ProjectMapEntry, labels map[string]string, cache map[partitionTouchKey]touchPartition, localKeys map[string]string) []reportingReply {
	result := make([]reportingReply, len(replies))
	for i, reply := range replies {
		result[i] = reply
		result[i].sessionResolved = sessionResolved
		result[i].touches = append([]reportingTouch(nil), reply.touches...)
		for j := range result[i].touches {
			touch := &result[i].touches[j]
			key := newPartitionTouchKey(touch.reference)
			part, ok := cache[key]
			if !ok {
				part = partitionTouch(scope, touch.reference, localKeys)
				cache[key] = part
			}
			part.register(projects, labels)
			touch.project = part.project
		}
	}
	return result
}

func mergeTouchEntry(first, next export.ProjectMapEntry) export.ProjectMapEntry {
	if first.ProjectKey == "" || first.Resolution == "" {
		return next
	}
	if first.Identity != nil && next.Identity != nil && first.Identity.RootKey != next.Identity.RootKey {
		identity := *first.Identity
		identity.RootKey = ""
		first.Identity = &identity
	}
	return first
}

// partitionTouchKey holds every reference field that decides a touch's group,
// so touches that share it share one partition.
type partitionTouchKey struct {
	label       string
	resolution  export.ProjectResolution
	identity    export.ProjectIdentity
	hasIdentity bool
}

func newPartitionTouchKey(ref export.ProjectReference) partitionTouchKey {
	key := partitionTouchKey{label: ref.DisplayLabel, resolution: ref.Resolution}
	if ref.Identity != nil {
		key.identity, key.hasIdentity = *ref.Identity, true
	}
	return key
}

// touchPartition is the computed partition of one touch reference: the project
// key its touches charge and the group entries it registers.
type touchPartition struct {
	project string
	groups  []touchPartitionGroup
}

type touchPartitionGroup struct {
	key   string
	entry export.ProjectMapEntry
	label string
}

// register publishes the groups, overwriting any entry from an earlier touch.
func (p touchPartition) register(projects map[string]export.ProjectMapEntry, labels map[string]string) {
	for _, group := range p.groups {
		projects[group.key] = group.entry
		labels[group.key] = group.label
	}
}

// partitionTouch computes the groups for one touch reference.
func partitionTouch(scope export.IdentityScope, ref export.ProjectReference, localKeys map[string]string) touchPartition {
	label := ref.DisplayLabel
	base := export.BuildProjectsMapWithScope([]string{label}, nil, scope)
	if ref.Identity != nil && ref.Identity.Kind == export.ProjectKindMachineRoot && localKeys[ref.Identity.Key] != "" {
		entry := base[label]
		entry.ProjectKey = localKeys[ref.Identity.Key]
		base[label] = entry
	}
	ref.ProjectKey = base[label].ProjectKey
	sessions := map[string]activity.SessionMeta{"touch": {SessionID: "touch", Project: label}}
	groups, _, groupLabels := partitionReportingProjects(sessions, base, map[string]export.ProjectReference{"touch": ref})
	part := touchPartition{project: sessions["touch"].Project}
	for key, value := range groups {
		entry := base[label]
		entry.Resolution, entry.Identity = ref.Resolution, export.ProjectCatalogIdentity(ref.Identity)
		if ref.Resolution == export.ProjectResolutionAmbiguous {
			entry.Identity = nil
		}
		entry.ProjectKey = key
		entry.DisplayLabel = value.DisplayLabel
		groupLabel := groupLabels[key]
		if ref.Identity != nil && ref.Identity.Kind == export.ProjectKindMachineRoot {
			groupLabel = ref.Identity.Key
		}
		part.groups = append(part.groups, touchPartitionGroup{key: key, entry: entry, label: groupLabel})
	}
	return part
}

// forSessions keeps only the replies of the given sessions.
func (r reportingReplies) forSessions(sessions []activity.SessionMeta) reportingReplies {
	result := make(reportingReplies, len(sessions))
	for _, session := range sessions {
		if replies, ok := r[session.SessionID]; ok {
			result[session.SessionID] = replies
		}
	}
	return result
}

func virtualReportingContributions(
	query activity.Query, sessions map[string]activity.SessionMeta, candidates []activity.IntervalCandidate,
	usage []activity.UsageRow, replies reportingReplies, selected map[string]bool,
) ([]activity.SessionMeta, []activity.IntervalCandidate, []activity.UsageRow, map[string]activity.SessionMeta) {
	virtual := map[string]activity.SessionMeta{}
	virtualID := func(id, project string) string {
		key := id + "\x00" + project
		if _, ok := virtual[key]; !ok {
			meta := sessions[id]
			meta.SessionID, meta.Project, meta.ProjectKey = key, project, project
			virtual[key] = meta
		}
		return key
	}
	accept := func(project string) bool { return len(selected) == 0 || selected[project] }
	var intervals []activity.IntervalCandidate
	ends := map[string]time.Time{}
	gap := time.Duration(query.GapCapSeconds) * time.Second
	for _, candidate := range candidates {
		start, end, ok := activity.EffectiveIntervalBounds(candidate.Start.Truncate(time.Microsecond), candidate.End.Truncate(time.Microsecond), query.RangeStart, query.EffectiveEnd, gap)
		if !ok {
			continue
		}
		if ends[candidate.SessionID].After(start) {
			start = ends[candidate.SessionID]
		}
		if !end.After(start) {
			continue
		}
		ends[candidate.SessionID] = end
		project := replies.project(candidate.SessionID, candidate.StartOrdinal, sessions[candidate.SessionID].Project)
		if !accept(project) {
			continue
		}
		candidate.Start, candidate.End = start, end
		candidate.SessionID = virtualID(candidate.SessionID, project)
		intervals = append(intervals, candidate)
	}
	var rows []activity.UsageRow
	for _, row := range usage {
		if _, ok := sessions[row.SessionID]; !ok {
			if len(selected) == 0 {
				rows = append(rows, row)
			}
			continue
		}
		project := replies.project(row.SourceSessionID, int(row.MessageOrdinal), sessions[row.SessionID].Project)
		if !accept(project) {
			continue
		}
		row.SessionID = virtualID(row.SessionID, project)
		row.Project = project
		rows = append(rows, row)
	}
	sort.SliceStable(intervals, func(i, j int) bool { return intervals[i].Start.Before(intervals[j].Start) })
	metas := make([]activity.SessionMeta, 0, len(virtual))
	for _, meta := range virtual {
		metas = append(metas, meta)
	}
	return metas, intervals, rows, virtual
}

func reportingReplyReference(id, project string, sessions map[string]activity.SessionMeta, references map[string]export.ProjectReference, replies reportingReplies) export.ProjectReference {
	if sessions[id].Project == project {
		return references[id]
	}
	items := replies[id]
	if items == nil {
		return export.ProjectReference{ProjectKey: project, Resolution: export.ProjectResolutionUnknown}
	}
	for _, reply := range slices.Backward(items) {
		for _, touch := range slices.Backward(reply.touches) {
			if touch.project == project {
				ref := touch.reference
				ref.ProjectKey = project
				return ref
			}
		}
	}
	return export.ProjectReference{ProjectKey: project, Resolution: export.ProjectResolutionUnknown}
}

type reportingTimedTouch struct {
	sessionID string
	touch     reportingTouch
}

// reportingCatalogInputs indexes timestamped touches once for the whole day.
func reportingCatalogInputs(gapSeconds float64, date time.Time, replies reportingReplies) (time.Duration, [24][]reportingTimedTouch) {
	var hours [24][]reportingTimedTouch
	end := date.Add(24 * time.Hour)
	for id, items := range replies {
		for _, reply := range items {
			for _, touch := range reply.touches {
				at, err := parseTimestamp(touch.timestamp)
				if err == nil && !at.Before(date) && at.Before(end) {
					index := int(at.Sub(date) / time.Hour)
					hours[index] = append(hours[index], reportingTimedTouch{id, touch})
				}
			}
		}
	}
	return time.Duration(gapSeconds) * time.Second, hours
}

// addReportingTouchCatalog includes touches made in the hour and touches from
// every reply contributing activity or usage to it.
func addReportingTouchCatalog(hour *export.ReportingHour, start, end time.Time, gap time.Duration, replies reportingReplies, sessions map[string]activity.SessionMeta, projects map[string]export.ProjectMapEntry, references map[string]export.ProjectReference, selected map[string]bool, candidates []activity.IntervalCandidate, usage []activity.UsageRow, source reportingDaySource, machine string, timed []reportingTimedTouch, startedHere func(string) bool) {
	contributing := make(map[string]map[int]bool)
	mark := func(id string, ordinal int) {
		items := replies[id]
		if items == nil {
			return
		}
		n := sort.Search(len(items), func(n int) bool { return items[n].start > ordinal }) - 1
		if n < 0 {
			return
		}
		if contributing[id] == nil {
			contributing[id] = make(map[int]bool)
		}
		contributing[id][n] = true
	}
	ends := map[string]time.Time{}
	for _, candidate := range candidates {
		first, last, ok := activity.EffectiveIntervalBounds(candidate.Start.Truncate(time.Microsecond), candidate.End.Truncate(time.Microsecond), start, end, gap)
		if !ok {
			continue
		}
		if ends[candidate.SessionID].After(first) {
			first = ends[candidate.SessionID]
		}
		if !last.After(first) {
			continue
		}
		ends[candidate.SessionID] = last
		mark(candidate.SessionID, candidate.StartOrdinal)
	}
	for _, row := range usage {
		if at, err := parseTimestamp(row.Timestamp); err == nil && !at.Before(start) && at.Before(end) {
			mark(row.SourceSessionID, int(row.MessageOrdinal))
		}
	}

	collector := newHourlyTouchCatalog(start, end, sessions, projects, selected)
	collector.startedHere = startedHere
	addReportingContributingTouches(contributing, replies, collector.add)
	addReportingTimedTouches(timed, sessions, source, machine, collector.add)
	collector.addFallbacks(contributing, replies, references)
	collector.write(hour)
}

func (c *hourlyTouchCatalog) addFallbacks(contributing map[string]map[int]bool, replies reportingReplies, references map[string]export.ProjectReference) {
	for id, indices := range contributing {
		session, ok := c.sessions[id]
		if !ok {
			continue
		}
		for index := range indices {
			if index < 0 || index >= len(replies[id]) {
				continue
			}
			if _, attributed := replies[id][index].attributedProject(); attributed {
				continue
			}
			c.add(id, reportingTouch{ordinal: replies[id][index].start, timestamp: c.start.Format(time.RFC3339Nano), project: session.Project, reference: references[id]})
		}
	}
}

type hourlyTouchChoice struct {
	entry   export.ProjectMapEntry
	ordinal int
	inHour  bool
}

type hourlyTouchCatalog struct {
	start, end time.Time
	sessions   map[string]activity.SessionMeta
	projects   map[string]export.ProjectMapEntry
	selected   map[string]bool
	bySession  map[string]map[string]hourlyTouchChoice
	// startedHere is nil unless the export marks start folders.
	startedHere func(string) bool
}

func newHourlyTouchCatalog(start, end time.Time, sessions map[string]activity.SessionMeta, projects map[string]export.ProjectMapEntry, selected map[string]bool) *hourlyTouchCatalog {
	return &hourlyTouchCatalog{start: start, end: end, sessions: sessions, projects: projects, selected: selected, bySession: map[string]map[string]hourlyTouchChoice{}}
}

func (c *hourlyTouchCatalog) add(id string, touch reportingTouch) {
	if _, known := c.sessions[id]; !known || len(c.selected) > 0 && !c.selected[touch.project] {
		return
	}
	if c.bySession[id] == nil {
		c.bySession[id] = map[string]hourlyTouchChoice{}
	}
	at, err := parseTimestamp(touch.timestamp)
	inHour := err == nil && !at.Before(c.start) && at.Before(c.end)
	old, exists := c.bySession[id][touch.project]
	if exists && (old.inHour && !inHour || old.inHour == inHour && old.ordinal > touch.ordinal) {
		return
	}
	entry := hourlyTouchEntry(c.projects[touch.project], touch.reference)
	c.bySession[id][touch.project] = hourlyTouchChoice{entry: entry, ordinal: touch.ordinal, inHour: inHour}
}

func hourlyTouchEntry(entry export.ProjectMapEntry, reference export.ProjectReference) export.ProjectMapEntry {
	entry.Resolution = reference.Resolution
	entry.Identity = export.ProjectCatalogIdentity(reference.Identity)
	if reference.Resolution == "" || reference.Resolution == export.ProjectResolutionResolved && reference.Identity == nil {
		entry.Resolution, entry.Identity = export.ProjectResolutionUnknown, nil
	} else if reference.Resolution != export.ProjectResolutionResolved {
		entry.Identity = nil
	}
	return entry
}

func (c *hourlyTouchCatalog) write(hour *export.ReportingHour) {
	merged := map[string]export.ProjectMapEntry{}
	outside := map[string]bool{}
	for _, id := range SortedKeys(c.bySession) {
		for project, choice := range c.bySession[id] {
			merged[project] = mergeTouchEntry(merged[project], choice.entry)
			// A touch charged to another project than the session's own is
			// outside work, even from a session that started in the folder.
			if c.startedHere == nil || !c.startedHere(id) || c.sessions[id].Project != project {
				outside[project] = true
			}
		}
	}
	for project, entry := range merged {
		entry.ProjectKey = ""
		entry.StartFolderOnly = c.startedHere != nil && !outside[project]
		if old, ok := hour.Joint.Projects[project]; ok {
			entry.StartFolderOnly = entry.StartFolderOnly && old.StartFolderOnly
		}
		hour.Joint.Projects[project] = entry
	}
}

func reportingContributionReferences(virtual map[string]activity.SessionMeta, usage []activity.UsageRow, sessions map[string]activity.SessionMeta, references map[string]export.ProjectReference, replies reportingReplies) map[string]export.ProjectReference {
	result := make(map[string]export.ProjectReference, len(virtual))
	for id, session := range virtual {
		original, _, _ := strings.Cut(id, "\x00")
		result[id] = reportingReplyReference(original, session.Project, sessions, references, replies)
	}
	for _, row := range usage {
		if row.SourceSessionID == "" {
			continue
		}
		ref := reportingReplyReference(row.SourceSessionID, row.Project, sessions, references, replies)
		if ref.Resolution != export.ProjectResolutionUnknown {
			result[row.SessionID] = ref
		}
	}
	return result
}

func addReportingTimedTouches(timed []reportingTimedTouch, sessions map[string]activity.SessionMeta, source reportingDaySource, machine string, add func(string, reportingTouch)) {
	for _, item := range timed {
		session, ok := sessions[item.sessionID]
		if ok && (machine == "" || source.sessionOrigin(session, export.ReportingTouchSchemaVersion) == machine) {
			add(item.sessionID, item.touch)
		}
	}
}

func addReportingContributingTouches(contributing map[string]map[int]bool, replies reportingReplies, add func(string, reportingTouch)) {
	for id, indices := range contributing {
		items, ok := replies[id]
		if !ok {
			continue
		}
		for index := range indices {
			if index < 0 || index >= len(items) {
				continue
			}
			for _, touch := range items[index].touches {
				add(id, touch)
			}
		}
	}
}

// scopedReplyFirstSeen counts each real session once, at its first selected
// contribution, even when several selected projects share the session.
func scopedReplyFirstSeen(start, end time.Time, sessions map[string]activity.SessionMeta, virtual map[string]activity.SessionMeta, candidates []activity.IntervalCandidate, usage []activity.UsageRow, labels map[string]string) map[int]reportingFirstSeenCounts {
	type first struct {
		at    time.Time
		timed bool
	}
	firstSession := map[string]first{}
	projects := map[string]time.Time{}
	models := map[string]time.Time{}
	record := func(id, model string, at time.Time, timed bool) {
		if at.Before(start) || !at.Before(end) {
			return
		}
		original, _, ok := strings.Cut(id, "\x00")
		if !ok {
			return
		}
		f, exists := firstSession[original]
		if !exists || at.Before(f.at) {
			f.at = at
		}
		f.timed = f.timed || timed
		firstSession[original] = f
		project := labels[virtual[id].Project]
		if project != "" {
			setEarlierReportingTime(projects, project, at)
		}
		if model != "" {
			setEarlierReportingTime(models, model, at)
		}
	}
	for _, c := range candidates {
		model := c.PriorModel
		if c.ClosingRole == "assistant" && c.ClosingModel != "" {
			model = c.ClosingModel
		}
		record(c.SessionID, model, c.Start, true)
	}
	for _, row := range usage {
		if at, err := parseTimestamp(row.Timestamp); err == nil {
			record(row.SessionID, row.Model, at, false)
		}
	}
	counts := map[int]reportingFirstSeenCounts{}
	for id, f := range firstSession {
		i, ok := reportingHourIndex(start, end, f.at)
		if !ok {
			continue
		}
		c := counts[i]
		c.sessions++
		meta := sessions[id]
		if meta.IsSubagent {
			c.subagentSessions++
		} else if meta.IsAutomated {
			c.automatedSessions++
		} else {
			c.interactiveSessions++
		}
		if !f.timed {
			c.untimedSessions++
		}
		counts[i] = c
	}
	for _, at := range projects {
		if i, ok := reportingHourIndex(start, end, at); ok {
			c := counts[i]
			c.projects++
			counts[i] = c
		}
	}
	for _, at := range models {
		if i, ok := reportingHourIndex(start, end, at); ok {
			c := counts[i]
			c.models++
			counts[i] = c
		}
	}
	return counts
}
