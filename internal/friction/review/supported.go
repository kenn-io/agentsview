package review

import "go.kenn.io/agentsview/internal/config"

// Supported reports whether the store can build Friction Log digests.
// readOnly is the store's current read-only state.
func Supported(store any, readOnly bool) bool {
	if local, ok := store.(interface{ ArchiveContent() config.ArchiveContent }); ok && local.ArchiveContent().UsageOnly() {
		return false
	}
	if capable, ok := store.(interface{ FrictionAvailable() bool }); ok {
		return capable.FrictionAvailable()
	}
	return !readOnly
}
