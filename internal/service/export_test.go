package service

import "time"

var CompactionSummariesWithPageSizeForTest = compactionSummaries

// WithFileLookupBudgetForTest replaces the time one request may spend on
// Docbank lookups.
func WithFileLookupBudgetForTest(budget time.Duration) DirectBackendOption {
	return func(b *directBackend) { b.fileLookupBudget = budget }
}
