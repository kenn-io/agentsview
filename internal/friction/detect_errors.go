package friction

// DetectErrors emits one signal per failed tool message that is not
// expected noise. It adapts jilog's detect_errors (detectors.rs:205-269):
// the caller sets Failed and Text from the archived tool call instead of
// passing a {"error","success"} JSON envelope, and Text is the error
// message.
func DetectErrors(msgs []Message, subjectID string) []Signal {
	out := []Signal{}
	// The stream is ordered by ordinal and call index. Each pass resolves
	// pending failures with the same retained input, once and in call order.
	type retryInput struct{ tool, input string }
	pending := make(map[retryInput][]int)
	for _, m := range msgs {
		if m.Role != "tool" {
			continue
		}
		input := retryInput{m.ToolName, m.InputJSON}
		if m.Passed && m.InputJSON != "" {
			indices := pending[input]
			for len(indices) > 0 {
				f := &out[indices[0]]
				ord, index := f.Ordinal, f.CallIndex
				if ord == nil || index == nil || m.Ordinal < *ord ||
					(m.Ordinal == *ord && m.CallIndex <= *index) {
					break
				}
				f.RepairOrdinal = new(m.Ordinal)
				indices = indices[1:]
			}
			if len(indices) == 0 {
				delete(pending, input)
			} else {
				pending[input] = indices
			}
		}
		if !m.Failed {
			continue
		}
		toolName := m.ToolName
		if toolName == "" {
			toolName = "unknown"
		}
		noiseName := m.NoiseName
		if noiseName == "" {
			noiseName = toolName
		}
		if isExpectedNoise(noiseName, m.Text) {
			continue
		}
		// Preserve historical content-derived findings even when the provider
		// reports exit zero, but do not enqueue a passed call for repair.
		if !m.Passed && m.InputJSON != "" {
			pending[input] = append(pending[input], len(out))
		}
		out = append(out, Signal{
			Kind:        KindError,
			SubjectID:   subjectID,
			SubjectKind: SubjectSession,
			Detector:    DetectorError,
			Text:        m.Text,
			ToolName:    toolName,
			Ordinal:     new(m.Ordinal),
			CallIndex:   new(m.CallIndex),
			ErrorKey:    ErrorKey(toolName, m.Text),
			OccurredAt:  m.Timestamp,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
