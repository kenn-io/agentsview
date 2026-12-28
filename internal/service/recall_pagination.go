package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db/recalldb"
)

const (
	RecallListCursorRecency = "recency"
	RecallListCursorRanked  = "ranked"
)

type RecallListCursor struct {
	Kind       string `json:"kind"`
	UpdatedAt  string `json:"updated_at"`
	ID         string `json:"id"`
	Offset     int    `json:"offset,omitempty"`
	Revision   string `json:"revision,omitempty"`
	FilterHash string `json:"filter_hash"`
}

// ErrStaleRecallPagination reports that the corpus changed between or during
// the pages of one walk. A cursor cannot say which entries were missed, so the
// caller starts over from the first page with the walk's original bounds.
var ErrStaleRecallPagination = errors.New(
	"recall corpus changed during pagination; restart from the first page " +
		"with the same original time bound(s), and keep the saved checkpoint " +
		"until the last page returns",
)

// ValidateRecallListQuery rejects a text search combined with a time bound.
// Ranked search pages cannot provide the chronological walk a checkpoint needs.
func ValidateRecallListQuery(query recalldb.RecallQuery) error {
	if strings.TrimSpace(query.Text) != "" && query.TimeBounded() {
		return fmt.Errorf(
			"%w: cannot combine search text with time bounds; omit the search query",
			recalldb.ErrInvalidRecallQuery,
		)
	}
	return nil
}

// RecallQueryRevisionProvider reports the revision that changes with every
// Recall entry or evidence write. An empty revision means tracking is unavailable.
type RecallQueryRevisionProvider interface {
	RecallQueryRevision(context.Context) (string, error)
}

// ListRecentRecallEntriesPage returns one recency page. Time-bounded pages
// carry the corpus revision in their cursor, because a write that shares the
// cursor's millisecond can sort behind it and be skipped.
func ListRecentRecallEntriesPage(
	ctx context.Context,
	store interface {
		ListRecallEntries(context.Context, recalldb.RecallQuery) ([]recalldb.RecallEntry, error)
	},
	query recalldb.RecallQuery,
	cursor *RecallListCursor,
) ([]recalldb.RecallResult, string, error) {
	pageLimit := recalldb.RecallLimit(query.Limit)
	bounded := query.TimeBounded()
	revisions, tracked := store.(RecallQueryRevisionProvider)
	tracked = tracked && bounded
	var revision string
	if tracked {
		var err error
		revision, err = revisions.RecallQueryRevision(ctx)
		if err != nil {
			return nil, "", err
		}
	}
	if cursor != nil {
		if cursor.Kind != RecallListCursorRecency {
			return nil, "", recalldb.ErrInvalidRecallQuery
		}
		if bounded && (revision == "" || cursor.Revision != revision) {
			return nil, "", ErrStaleRecallPagination
		}
		query.CursorUpdatedAt = cursor.UpdatedAt
		query.CursorID = cursor.ID
	}
	query.ProbeNext = true
	entries, err := store.ListRecallEntries(ctx, query)
	if err != nil {
		return nil, "", err
	}
	if tracked {
		current, err := revisions.RecallQueryRevision(ctx)
		if err != nil {
			return nil, "", err
		}
		if current != revision {
			return nil, "", ErrStaleRecallPagination
		}
	}
	if entries == nil {
		entries = []recalldb.RecallEntry{}
	}
	hasMore := len(entries) > pageLimit
	if hasMore {
		entries = entries[:pageLimit]
	}
	results := make([]recalldb.RecallResult, 0, len(entries))
	for _, entry := range entries {
		results = append(results, recalldb.RecallResult{RecallEntry: entry})
	}
	if !hasMore {
		return results, "", nil
	}
	if bounded && revision == "" {
		return nil, "", fmt.Errorf(
			"%w: this store cannot page a time-bounded list safely; "+
				"narrow the bounds or filters to fit one page",
			recalldb.ErrInvalidRecallQuery,
		)
	}
	last := entries[len(entries)-1]
	filterHash, err := RecallListFilterHash(query)
	if err != nil {
		return nil, "", err
	}
	nextCursor, err := EncodeRecallListCursor(RecallListCursor{
		Kind:       RecallListCursorRecency,
		UpdatedAt:  last.UpdatedAt,
		ID:         last.ID,
		Revision:   revision,
		FilterHash: filterHash,
	})
	if err != nil {
		return nil, "", err
	}
	return results, nextCursor, nil
}

func RecallListFilterHash(query recalldb.RecallQuery) (string, error) {
	query.CursorUpdatedAt = ""
	query.CursorID = ""
	query.ProbeNext = false
	data, err := json.Marshal(query)
	if err != nil {
		return "", fmt.Errorf("%w: encode recall filters: %w", recalldb.ErrInvalidRecallQuery, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func EncodeRecallListCursor(cursor RecallListCursor) (string, error) {
	data, err := json.Marshal(cursor)
	if err != nil {
		return "", fmt.Errorf("encode recall cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func DecodeRecallListCursor(raw string) (RecallListCursor, error) {
	var cursor RecallListCursor
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return cursor, err
	}
	if err := json.Unmarshal(
		data, &cursor, json.RejectUnknownMembers(true),
	); err != nil {
		return cursor, err
	}
	if cursor.FilterHash == "" {
		return RecallListCursor{}, recalldb.ErrInvalidRecallQuery
	}
	switch cursor.Kind {
	case RecallListCursorRecency:
		if cursor.UpdatedAt == "" || cursor.ID == "" || cursor.Offset != 0 {
			return RecallListCursor{}, recalldb.ErrInvalidRecallQuery
		}
	case RecallListCursorRanked:
		if cursor.UpdatedAt != "" || cursor.ID != "" ||
			cursor.Offset <= 0 ||
			cursor.Offset >= recalldb.MaxRecallEntryLimit ||
			cursor.Revision == "" {
			return RecallListCursor{}, recalldb.ErrInvalidRecallQuery
		}
	default:
		return RecallListCursor{}, recalldb.ErrInvalidRecallQuery
	}
	return cursor, nil
}
