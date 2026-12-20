package db

// DialogueFingerprintValues preserves message positions and NULL versus empty
// dialogue. It returns nil when every value is NULL so callers can omit the
// field and preserve fingerprints from before dialogue was included.
func DialogueFingerprintValues(messages []Message) []*string {
	var dialogue []*string
	for i, m := range messages {
		if m.DialogueText != nil {
			if dialogue == nil {
				dialogue = make([]*string, len(messages))
			}
			dialogue[i] = m.DialogueText
		}
	}
	return dialogue
}

// MessageLocation is a message's recorded working directory and git branch as
// fingerprints carry them. Message keeps both out of JSON, so JSON-encoded
// fingerprints add them through MessageLocationFingerprintValues.
type MessageLocation struct {
	Cwd       string `json:",omitzero"`
	GitBranch string `json:",omitzero"`
}

// MessageLocationFingerprintValues preserves message positions and returns nil
// when no message has a location, so sessions without one keep fingerprints
// encoded before the columns existed.
func MessageLocationFingerprintValues(messages []Message) []MessageLocation {
	var locations []MessageLocation
	for i, m := range messages {
		if m.Cwd == "" && m.GitBranch == "" {
			continue
		}
		if locations == nil {
			locations = make([]MessageLocation, len(messages))
		}
		locations[i] = MessageLocation{Cwd: m.Cwd, GitBranch: m.GitBranch}
	}
	return locations
}
