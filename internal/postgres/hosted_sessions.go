package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/parser"
)

func (h *HostedStore) GetSession(ctx context.Context, id string) (*db.Session, error) {
	return h.getSession(ctx, id, false)
}

func (h *HostedStore) GetSessionFull(ctx context.Context, id string) (*db.Session, error) {
	return h.getSession(ctx, id, true)
}

func (h *HostedStore) getSession(ctx context.Context, id string, full bool) (*db.Session, error) {
	return hostedRead(ctx, h, func(h *HostedStore, _ hostedRevision) (*db.Session, error) {
		target, err := h.resolve(ctx, id)
		if err != nil || target.SessionID == "" {
			return nil, err
		}
		var s *db.Session
		if full {
			s, err = h.physical.GetSessionFull(ctx, target.SessionID)
		} else {
			s, err = h.physical.GetSession(ctx, target.SessionID)
		}
		if err != nil || s == nil {
			return s, err
		}
		out := *s
		r := hostedRefs{}
		r.session(&out)
		err = r.mapIDs(ctx, h)
		return &out, err
	})
}

func (h *HostedStore) ListSessions(ctx context.Context, f db.SessionFilter) (listingdb.SessionPage, error) {
	return hostedRead(ctx, h, func(h *HostedStore, rev hostedRevision) (listingdb.SessionPage, error) {
		q := f
		var err error
		if f.IDs != nil {
			q.IDs, err = h.resolveBatch(ctx, f.IDs, false, false)
			if err != nil {
				return listingdb.SessionPage{}, err
			}
			if q.IDs == nil {
				q.IDs = []string{}
			}
			q.IDsExact = true
		}
		q.Cursor, err = h.openCursor(f.Cursor, rev)
		if err != nil {
			return listingdb.SessionPage{}, err
		}
		p, err := h.physical.ListSessions(ctx, q)
		if err != nil {
			return p, err
		}
		p.Sessions = slices.Clone(p.Sessions)
		r := hostedRefs{}
		for i := range p.Sessions {
			r.session(&p.Sessions[i])
		}
		if err = r.mapIDs(ctx, h); err != nil {
			return p, err
		}
		p.NextCursor, err = h.sealCursor(p.NextCursor, rev)
		return p, err
	})
}

func (h *HostedStore) GetSidebarSessionIndex(ctx context.Context, f db.SessionFilter) (listingdb.SidebarSessionIndex, error) {
	return hostedRead(ctx, h, func(h *HostedStore, rev hostedRevision) (listingdb.SidebarSessionIndex, error) {
		q := f
		var err error
		q.Cursor, err = h.openCursor(f.Cursor, rev)
		if err != nil {
			return listingdb.SidebarSessionIndex{}, err
		}
		if f.SessionID != "" {
			target, err := h.resolve(ctx, f.SessionID)
			if err != nil || target.SessionID == "" {
				return listingdb.SidebarSessionIndex{Sessions: []listingdb.SidebarSessionIndexRow{}}, err
			}
			q.SessionID = target.SessionID
		}
		p, err := h.physical.GetSidebarSessionIndex(ctx, q)
		if err != nil {
			return p, err
		}
		p.Sessions = slices.Clone(p.Sessions)
		r := hostedRefs{}
		for i := range p.Sessions {
			r.add(&p.Sessions[i].ID)
			r.sourceMachines(p.Sessions[i].ID, &p.Sessions[i].SourceMachines)
			r.parent(p.Sessions[i].ID, &p.Sessions[i].ParentSessionID, &p.Sessions[i].ParentSessionIDs)
		}
		if err = r.mapIDs(ctx, h); err != nil {
			return p, err
		}
		p.NextCursor, err = h.sealCursor(p.NextCursor, rev)
		return p, err
	})
}

func (h *HostedStore) GetChildSessions(ctx context.Context, id string) ([]db.Session, error) {
	return hostedRead(ctx, h, func(h *HostedStore, _ hostedRevision) ([]db.Session, error) {
		target, err := h.resolve(ctx, id)
		if err != nil || target.SessionID == "" {
			return nil, err
		}
		var children []db.Session
		if target.Legacy {
			children, err = h.physical.GetChildSessions(ctx, target.SessionID)
		} else {
			rows, e := h.physical.pg.QueryContext(ctx, `SELECT `+pgSessionCols+` FROM sessions WHERE id IN (SELECT owner.session_id `+hostedLinkFromSQL+` AND e.kind='parent' AND target.session_id=$1) AND deleted_at IS NULL ORDER BY COALESCE(started_at,created_at),id`, target.SessionID)
			if e != nil {
				return nil, e
			}
			defer rows.Close()
			children, err = scanPGSessionRows(rows)
			rows.Close()
		}
		s := children
		if err != nil {
			return nil, err
		}
		s = slices.Clone(s)
		r := hostedRefs{}
		for i := range s {
			s[i].ParentSessionID = nil
			r.session(&s[i])
		}
		err = r.mapIDs(ctx, h)
		for i := range s {
			parent := target.PublicID
			s[i].ParentSessionID = &parent
		}
		return s, err
	})
}

func (h *HostedStore) GetChildSessionsForUsage(
	ctx context.Context, parentIDs []string,
) (map[string][]listingdb.UsageDescendant, error) {
	unique := listingdb.UniqueNonEmptyStrings(parentIDs)
	if len(unique) == 0 {
		return map[string][]listingdb.UsageDescendant{}, ctx.Err()
	}
	return hostedRead(ctx, h, func(h *HostedStore, _ hostedRevision) (map[string][]listingdb.UsageDescendant, error) {
		type parentBinding struct {
			requested string
			publicID  string
		}
		legacyBindings := make(map[string][]parentBinding)
		rawBindings := make(map[string][]parentBinding)
		var legacyIDs, rawIDs []string
		for _, alias := range unique {
			target, err := h.resolve(ctx, alias)
			if err != nil {
				return nil, err
			}
			if target.SessionID == "" {
				continue
			}
			binding := parentBinding{requested: alias, publicID: target.PublicID}
			if target.Legacy {
				if _, ok := legacyBindings[target.SessionID]; !ok {
					legacyIDs = append(legacyIDs, target.SessionID)
				}
				legacyBindings[target.SessionID] = append(legacyBindings[target.SessionID], binding)
			} else {
				if _, ok := rawBindings[target.SessionID]; !ok {
					rawIDs = append(rawIDs, target.SessionID)
				}
				rawBindings[target.SessionID] = append(rawBindings[target.SessionID], binding)
			}
		}
		out := make(map[string][]listingdb.UsageDescendant, len(unique))
		if len(legacyIDs) > 0 {
			byPhysical, err := h.physical.GetChildSessionsForUsage(ctx, legacyIDs)
			if err != nil {
				return nil, err
			}
			for physicalParent, children := range byPhysical {
				for _, binding := range legacyBindings[physicalParent] {
					cloned := slices.Clone(children)
					for i := range cloned {
						cloned[i].ParentSessionID = binding.publicID
					}
					out[binding.requested] = append(out[binding.requested], cloned...)
				}
			}
		}
		if len(rawIDs) > 0 {
			err := db.QueryChunkedSize(rawIDs, pgChildUsageBatchSize, func(chunk []string) error {
				rows, err := h.physical.pg.QueryContext(ctx,
					`SELECT DISTINCT target.session_id, own_session.id, own_session.relationship_type, own_session.agent,
						own_session.user_message_count, own_session.total_output_tokens, own_session.peak_context_tokens,
						own_session.has_total_output_tokens, own_session.has_peak_context_tokens,
						own_session.data_version,
						COALESCE(own_session.started_at, own_session.created_at) AS sort_at
					`+hostedLinkFromSQL+`
					  AND e.kind = 'parent'
					  AND target.session_id = ANY($1)
					  AND own_session.deleted_at IS NULL
					ORDER BY sort_at ASC, own_session.id ASC`, chunk)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var physicalParent string
					var sortAt any
					var child listingdb.UsageDescendant
					if err := rows.Scan(
						&physicalParent,
						&child.ID,
						&child.RelationshipType,
						&child.Agent,
						&child.UserMessageCount,
						&child.TotalOutputTokens,
						&child.PeakContextTokens,
						&child.HasTotalOutputTokens,
						&child.HasPeakContextTokens,
						&child.DataVersion,
						&sortAt,
					); err != nil {
						return err
					}
					for _, binding := range rawBindings[physicalParent] {
						entry := child
						entry.ParentSessionID = binding.publicID
						out[binding.requested] = append(out[binding.requested], entry)
					}
				}
				return rows.Err()
			})
			if err != nil {
				return nil, err
			}
		}
		refs := hostedRefs{}
		for parent := range out {
			children := out[parent]
			for i := range children {
				refs.add(&children[i].ID)
			}
			out[parent] = children
		}
		if err := refs.mapIDs(ctx, h); err != nil {
			return nil, err
		}
		return out, nil
	})
}

func (h *HostedStore) FindSessionIDsByPartial(ctx context.Context, partial string, limit int) ([]string, error) {
	return h.findAliases(ctx, partial, limit, false)
}

func (h *HostedStore) FindSessionIDsByRawSuffix(ctx context.Context, suffix string, limit int) ([]string, error) {
	return h.findAliases(ctx, suffix, limit, true)
}

func (h *HostedStore) findAliases(ctx context.Context, term string, limit int, suffix bool) ([]string, error) {
	if limit <= 0 || limit > db.MaxSessionLimit {
		limit = db.MaxSessionLimit
	}
	return hostedRead(ctx, h, func(h *HostedStore, _ hostedRevision) ([]string, error) {
		if suffix {
			var trashed bool
			err := h.physical.pg.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE provenance_kind='legacy' AND id=$1 AND deleted_at IS NOT NULL)`, term).Scan(&trashed)
			if err != nil {
				return nil, err
			}
			if trashed {
				return nil, db.ErrSessionTrashed
			}
		}
		predicate := `strpos(a.alias_id,$1)>0`
		if suffix {
			predicate = `(a.alias_id=$1 OR right(a.alias_id,length($1)+1)=':'||$1 OR right(a.alias_id,length($1)+1)='~'||$1)`
		}
		rows, err := h.physical.pg.QueryContext(ctx, `SELECT DISTINCT s.id FROM raw_session_public_aliases a JOIN raw_session_branches b ON b.group_id=a.group_id AND (a.anchor_branch='' OR a.anchor_branch=b.branch_id) JOIN sessions s ON s.id=b.session_id WHERE b.active AND s.deleted_at IS NULL AND NOT COALESCE(`+rawBranchExclusionSQL("b", "")+`,false) AND `+predicate+` UNION SELECT id FROM sessions WHERE provenance_kind='legacy' AND deleted_at IS NULL AND `+func() string {
			if suffix {
				return `(id=$1 OR right(id,length($1)+1)=':'||$1 OR right(id,length($1)+1)='~'||$1)`
			}
			return `strpos(id,$1)>0`
		}()+` ORDER BY 1 LIMIT $2`, term, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		r := hostedRefs{}
		for i := range ids {
			r.add(&ids[i])
		}
		err = r.mapIDs(ctx, h)
		slices.Sort(ids)
		return slices.Compact(ids), err
	})
}

func (h *HostedStore) GetMessages(ctx context.Context, id string, from, limit int, asc bool) ([]db.Message, error) {
	return h.readMessages(ctx, id, func(h *HostedStore, p string) ([]db.Message, error) {
		return h.physical.GetMessages(ctx, p, from, limit, asc)
	})
}

func (h *HostedStore) GetMessagesWindow(ctx context.Context, id string, w db.MessageWindow) ([]db.Message, error) {
	return h.readMessages(ctx, id, func(h *HostedStore, p string) ([]db.Message, error) { return h.physical.GetMessagesWindow(ctx, p, w) })
}

func (h *HostedStore) GetAllMessages(ctx context.Context, id string) ([]db.Message, error) {
	return h.readMessages(ctx, id, func(h *HostedStore, p string) ([]db.Message, error) { return h.physical.GetAllMessages(ctx, p) })
}

func (h *HostedStore) readMessages(ctx context.Context, id string, read func(*HostedStore, string) ([]db.Message, error)) ([]db.Message, error) {
	return hostedRead(ctx, h, func(h *HostedStore, _ hostedRevision) ([]db.Message, error) {
		target, err := h.resolve(ctx, id)
		if err != nil || target.SessionID == "" {
			return nil, err
		}
		msgs, err := read(h, target.SessionID)
		if err != nil {
			return nil, err
		}
		r := hostedRefs{}
		msgs = r.messages(msgs)
		err = r.mapIDs(ctx, h)
		return msgs, err
	})
}

func hostedDetail[T any](ctx context.Context, h *HostedStore, id string, read func(*HostedStore, string) (T, error)) (T, error) {
	return hostedRead(ctx, h, func(h *HostedStore, _ hostedRevision) (T, error) {
		target, err := h.resolve(ctx, id)
		if err != nil || target.SessionID == "" {
			var zero T
			return zero, err
		}
		return read(h, target.SessionID)
	})
}

func (h *HostedStore) GetResumeModelCounts(ctx context.Context, id string) ([]db.ModelCount, error) {
	return hostedDetail(ctx, h, id, func(h *HostedStore, p string) ([]db.ModelCount, error) {
		return h.physical.GetResumeModelCounts(ctx, p)
	})
}

func (h *HostedStore) GetSessionActivity(ctx context.Context, id string) (*analyticsdb.SessionActivityResponse, error) {
	return hostedDetail(ctx, h, id, func(h *HostedStore, p string) (*analyticsdb.SessionActivityResponse, error) {
		return h.physical.GetSessionActivity(ctx, p)
	})
}

func (h *HostedStore) SearchSession(ctx context.Context, id, query string) ([]int, error) {
	return hostedDetail(ctx, h, id, func(h *HostedStore, p string) ([]int, error) { return h.physical.SearchSession(ctx, p, query) })
}

func (h *HostedStore) GetProviderResumeID(ctx context.Context, id string) (string, error) {
	return hostedRead(ctx, h, func(h *HostedStore, _ hostedRevision) (string, error) {
		target, err := h.resolve(ctx, id)
		if err != nil {
			return "", err
		}
		if target.SessionID == "" {
			return "", &db.SessionIdentityError{State: "gone"}
		}
		session, err := h.physical.GetSessionFull(ctx, target.SessionID)
		if err != nil {
			return "", err
		}
		if session == nil {
			return "", &db.SessionIdentityError{State: "gone"}
		}
		if session.SourceSessionID != "" && !isClaudeChild(session) {
			return session.SourceSessionID, nil
		}
		_, memberID := parser.StripHostPrefix(target.SessionID) // SSH sync adds the host
		if !target.Legacy {
			// Without a usable source ID, groups are scoped to the parser member.
			// Public aliases and projected row IDs are not provider resume IDs.
			err = h.physical.pg.QueryRowContext(ctx, `SELECT member_id FROM raw_session_branches
				WHERE group_id=$1 AND session_id=$2 AND active ORDER BY branch_id LIMIT 1`, target.GroupID, target.SessionID).Scan(&memberID)
			if err != nil {
				return "", err
			}
		}
		return strings.TrimPrefix(memberID, session.Agent+":"), nil
	})
}

// A Claude subagent or fork records its conversation's ID as its source ID,
// which would hide what it is from the resume route.
func isClaudeChild(s *db.Session) bool {
	return s.Agent == "claude" && (s.RelationshipType == "subagent" || s.RelationshipType == "fork")
}

// GetSessionTreeMarker reads hosted identity and content in one snapshot.
func (h *HostedStore) GetSessionTreeMarker(ctx context.Context, id string) (db.SessionTreeSnapshot, error) {
	return hostedRead(ctx, h, func(h *HostedStore, _ hostedRevision) (db.SessionTreeSnapshot, error) {
		target, err := h.resolve(ctx, id)
		if err != nil {
			return db.SessionTreeSnapshot{}, err
		}
		if target.SessionID == "" {
			return db.SessionTreeSnapshot{}, errors.New("session not found")
		}
		membership := `parent_session_id = $1`
		if !target.Legacy {
			membership = `id IN (SELECT owner.session_id ` + hostedLinkFromSQL + ` AND e.kind='parent' AND target.session_id=$1)`
		}
		rows, err := h.physical.pg.QueryContext(ctx, "SELECT id, "+sessionVersionColumns+", COALESCE(raw_content_revision, ''), COALESCE(raw_group_id, '') FROM sessions WHERE id=$1 OR (("+membership+") AND deleted_at IS NULL)", target.SessionID)
		if err != nil {
			return db.SessionTreeSnapshot{}, err
		}
		defer rows.Close()
		var entries []db.SessionTreeEntry
		groups := map[string]string{}
		var groupIDs []string
		for rows.Next() {
			var e db.SessionTreeEntry
			var v sessionVersionRow
			var content, group string
			fields := append([]any{&e.ID}, v.fields()...)
			fields = append(fields, &content, &group)
			if err := rows.Scan(fields...); err != nil {
				return db.SessionTreeSnapshot{}, err
			}
			e.Count, e.Version = v.count, v.version()
			e.State = &db.SessionTreeState{State: db.SessionWatchResolved, ContentRevision: content}
			groups[e.ID] = group
			if group != "" {
				groupIDs = append(groupIDs, group)
			}
			entries = append(entries, e)
		}
		if err := rows.Err(); err != nil {
			return db.SessionTreeSnapshot{}, err
		}
		rows.Close()
		var parent *db.SessionTreeEntry
		var children []db.SessionTreeEntry
		for _, e := range entries {
			if e.ID == target.SessionID {
				parent = &e
			} else {
				children = append(children, e)
			}
		}
		if parent == nil {
			return db.SessionTreeSnapshot{}, errors.New("session not found")
		}
		entries = append([]db.SessionTreeEntry{*parent}, children...)
		variants := map[string][]string{}
		if len(groupIDs) > 0 {
			rows, err := h.physical.pg.QueryContext(ctx, `SELECT b.group_id, g.base_alias, min(b.branch_id) FROM raw_session_branches b JOIN raw_session_groups g ON g.group_id=b.group_id WHERE b.group_id=ANY($1) AND b.active AND NOT COALESCE(`+rawBranchExclusionSQL("b", "")+`,false) GROUP BY b.group_id,g.base_alias,b.session_id ORDER BY b.group_id,min(b.branch_id)`, groupIDs)
			if err != nil {
				return db.SessionTreeSnapshot{}, err
			}
			defer rows.Close()
			for rows.Next() {
				var group, base, branch string
				if err := rows.Scan(&group, &base, &branch); err != nil {
					return db.SessionTreeSnapshot{}, err
				}
				variants[group] = append(variants[group], base+"~"+branch)
			}
			if err := rows.Err(); err != nil {
				return db.SessionTreeSnapshot{}, err
			}
			rows.Close()
		}
		refs := hostedRefs{}
		for i := range entries {
			entries[i].State.Variants = variants[groups[entries[i].ID]]
			refs.add(&entries[i].ID)
		}
		if err := refs.mapIDs(ctx, h); err != nil {
			return db.SessionTreeSnapshot{}, err
		}
		for i := range entries {
			entries[i].State.PublicID = entries[i].ID
		}
		return db.NewSessionTreeSnapshot(entries)
	})
}
