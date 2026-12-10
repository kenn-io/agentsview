package service

import (
	"os"

	"go.kenn.io/agentsview/internal/config"
)

// WithConfiguredT3Code lets raw session ID lookups on a local archive resolve
// T3 Code thread links and IDs through T3's own database on this machine.
func WithConfiguredT3Code() DirectBackendOption {
	home, err := os.UserHomeDir()
	if err != nil {
		return func(*directBackend) {}
	}
	path := config.T3CodeStateDB(home)
	return func(b *directBackend) { b.t3State = path }
}
