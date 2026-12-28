package sourcefile

import (
	"fmt"
)

// RetryCause records one provider result held for retry and why.
type RetryCause struct {
	SessionID string
	Path      string
	Reason    string
}

func (c RetryCause) String() string {
	reason := c.Reason
	if reason == "" {
		reason = "no reason given"
	}
	if c.SessionID == "" {
		return fmt.Sprintf("%s: %s", c.Path, reason)
	}
	return fmt.Sprintf("%s (%s): %s", c.SessionID, c.Path, reason)
}
