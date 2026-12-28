package sourceset

import "go.kenn.io/agentsview/internal/parser"

func withWatchRootPlanningCapability(caps parser.Capabilities) parser.Capabilities {
	caps.Source.WatchRoots = parser.CapabilitySupported
	return caps
}

// WithPollMetadataScan declares that the provider's WatchPlan names every file
// whose change fallback polling acts on. See SourceCapabilities.PollMetadataScan.
func WithPollMetadataScan(caps parser.Capabilities) parser.Capabilities {
	caps.Source.PollMetadataScan = parser.CapabilitySupported
	return caps
}

func JSONLFileProviderSourceCapabilities() parser.SourceCapabilities {
	return parser.SourceCapabilities{
		DiscoverSources:      parser.CapabilitySupported,
		WatchSources:         parser.CapabilitySupported,
		ClassifyChangedPath:  parser.CapabilitySupported,
		FindSource:           parser.CapabilitySupported,
		CompositeFingerprint: parser.CapabilitySupported,
		MultiSessionSource:   parser.CapabilityNotApplicable,
		PerSessionErrors:     parser.CapabilityNotApplicable,
		ExcludedSessions:     parser.CapabilityNotApplicable,
		ForceReplaceOnParse:  parser.CapabilityNotApplicable,
	}
}
