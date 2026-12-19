package db

// ModelSourceFingerprintValues keeps positions and omits sessions whose sources
// are all unknown, preserving their existing mirror fingerprints.
func ModelSourceFingerprintValues(messages []Message) []string {
	var values []string
	for i, m := range messages {
		if m.ModelSource == "" {
			continue
		}
		if values == nil {
			values = make([]string, len(messages))
		}
		values[i] = m.ModelSource
	}
	return values
}
