package db

// WantsExclusionCounts keeps cursor pages and fully included lists cheap.
func (f SessionFilter) WantsExclusionCounts() bool {
	return f.ExclusionCounts != nil && f.Cursor == "" &&
		(f.ExcludeOneShot || f.ExcludeAutomated || !f.IncludeChildren)
}
