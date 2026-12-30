package listingdb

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
	DataVersion          int
}
