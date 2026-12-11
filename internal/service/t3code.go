package service

// WithT3Code lets raw session ID lookups on a local archive resolve T3 Code
// thread links and IDs through the T3 state database at path. An empty path
// turns the lookup off.
func WithT3Code(path string) DirectBackendOption {
	return func(b *directBackend) { b.t3State = path }
}
