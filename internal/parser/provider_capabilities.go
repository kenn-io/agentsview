package parser

func withWatchRootPlanningCapability(caps Capabilities) Capabilities {
	caps.Source.WatchRoots = CapabilitySupported
	return caps
}

// WithPollMetadataScan declares that the provider's WatchPlan names every file
// whose change fallback polling acts on. See SourceCapabilities.PollMetadataScan.
func WithPollMetadataScan(caps Capabilities) Capabilities {
	caps.Source.PollMetadataScan = CapabilitySupported
	return caps
}

func JSONLFileProviderSourceCapabilities() SourceCapabilities {
	return SourceCapabilities{
		DiscoverSources:      CapabilitySupported,
		WatchSources:         CapabilitySupported,
		ClassifyChangedPath:  CapabilitySupported,
		FindSource:           CapabilitySupported,
		CompositeFingerprint: CapabilitySupported,
		MultiSessionSource:   CapabilityNotApplicable,
		PerSessionErrors:     CapabilityNotApplicable,
		ExcludedSessions:     CapabilityNotApplicable,
		ForceReplaceOnParse:  CapabilityNotApplicable,
	}
}
