package db

// ErrReadOnly is returned by write methods on read-only store
// implementations (e.g. the PostgreSQL reader).
var ErrReadOnly = readOnlyError{}

type readOnlyError struct{}

func (readOnlyError) Error() string { return "not available in remote mode" }

// UsageDescendant holds the session fields needed to traverse delegated
// descendants and combine their usage without loading full session rows.
type UsageDescendant struct {
	ID                   string
	ParentSessionID      string
	RelationshipType     string
	Agent                string
	UserMessageCount     int
	TotalOutputTokens    int
	PeakContextTokens    int
	HasTotalOutputTokens bool
	HasPeakContextTokens bool
}
