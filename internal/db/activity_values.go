package db

import (
	"context"
	"database/sql"
)

func StableSortContext[T any](
	ctx context.Context, values []T, less func(a, b T) bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(values) < 2 {
		return nil
	}
	scratch := make([]T, len(values))
	source, target := values, scratch
	for width := 1; width < len(values); width *= 2 {
		for left := 0; left < len(values); left += 2 * width {
			if err := ctx.Err(); err != nil {
				return err
			}
			middle := min(left+width, len(values))
			right := min(left+2*width, len(values))
			i, j := left, middle
			for k := left; k < right; k++ {
				if k&255 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				if j >= right || i < middle && !less(source[j], source[i]) {
					target[k] = source[i]
					i++
				} else {
					target[k] = source[j]
					j++
				}
			}
		}
		source, target = target, source
		if width > len(values)/2 {
			break
		}
	}
	if &source[0] != &values[0] {
		for i := range values {
			if i&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			values[i] = source[i]
		}
	}
	return ctx.Err()
}

// NullInt64Pointer converts a nullable message ordinal into the pointer
// shape SessionUsageBreakdownEntry and activity.UsageRow use.
func NullInt64Pointer(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	out := int(v.Int64)
	return &out
}

// UsageRowMessageOrdinal renders a nullable message ordinal in
// activity.UsageRow's COALESCE(message_ordinal, -1) convention.
func UsageRowMessageOrdinal(v sql.NullInt64) int64 {
	if !v.Valid {
		return -1
	}
	return v.Int64
}

func ActivityLaunchedSQL() string {
	return `EXISTS (SELECT 1 FROM session_external_parents ep WHERE ep.session_id = s.id AND ep.parent_session_id = s.parent_session_id AND s.relationship_type = 'subagent' AND COALESCE(s.parser_parent_session_id, '') = '' AND NOT ` + spawnEdgeExistsSQL("s") + `)`
}
