package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestVectorUnavailableReason(t *testing.T) {
	for _, tc := range []struct {
		name, version, reason string
		halfvec               bool
	}{
		{"missing extension", "", "pgvector extension unavailable", false},
		{"missing halfvec", "0.6.2", "pgvector 0.6.2 lacks the halfvec type; upgrade to pgvector 0.8.0+", false},
		{"four-part missing halfvec", "0.8.1.3", "pgvector 0.8.1.3 lacks the halfvec type; upgrade to pgvector 0.8.0+", false},
		{"old version", "0.7.4", "pgvector 0.7.4 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"old two-part version", "0.7", "pgvector 0.7 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"old four-part version", "0.7.4.1", "pgvector 0.7.4.1 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"old four-part with build metadata", "0.7.4.1+rds.1", "pgvector 0.7.4.1+rds.1 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"minimum two-part version", "0.8", "", true},
		{"minimum version", "0.8.0", "", true},
		{"minimum four-part version", "0.8.0.0", "", true},
		{"minimum four-part patch", "0.8.0.1", "", true},
		{"alibaba cloud rds version", "0.8.1.3", "", true},
		{"five-part numeric version", "0.8.1.3.1", "", true},
		{"newer version", "0.10.0", "", true},
		{"major version", "1.0.0", "", true},
		{"major four-part version", "1.0.0.1", "", true},
		{"build metadata on minimum", "0.8.0+rds.1", "", true},
		{"build metadata on old version", "0.7.4+rds.1", "pgvector 0.7.4+rds.1 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"four-part with build metadata", "0.8.1.3+rds.1", "", true},
		{"four-part with hyphenated build metadata", "0.8.0.1+rds-1", "", true},
		{"prerelease of minimum", "0.8.0-rc1", "pgvector 0.8.0-rc1 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"prerelease of minimum four-part", "0.8.0.0-rc1", "pgvector 0.8.0.0-rc1 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"prerelease of minimum four-part patch", "0.8.0.1-rc1", "pgvector 0.8.0.1-rc1 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"prerelease above minimum", "0.8.1-rc1", "", true},
		{"vendor hyphen suffix above minimum", "0.8.1-rds.1", "", true},
		{"four-part prerelease above minimum", "0.8.1.3-rc1", "", true},
		{"invalid prerelease leading zero", "0.8.1-alpha.01", "pgvector 0.8.1-alpha.01 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"invalid four-part prerelease leading zero", "0.8.1.3-alpha.01", "pgvector 0.8.1.3-alpha.01 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"leading zero in minor", "0.08.1.3", "pgvector 0.08.1.3 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"leading zero in patch", "0.8.01.3", "pgvector 0.8.01.3 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"non-numeric fourth component", "0.8.0.extra", "pgvector 0.8.0.extra lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"trailing junk", "0.8.1.3junk", "pgvector 0.8.1.3junk lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"trailing dot", "0.8.1.", "pgvector 0.8.1. lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"empty component", "0.8.1..3", "pgvector 0.8.1..3 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"empty prerelease suffix", "0.8.1.3-", "pgvector 0.8.1.3- lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"empty build metadata", "0.8.1.3+", "pgvector 0.8.1.3+ lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"leading v prefix", "v0.8.1.3", "pgvector v0.8.1.3 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"whitespace suffix", "0.8.1.3 ", "pgvector 0.8.1.3  lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"non-ascii digit", "0.8.1.\u0663", "pgvector 0.8.1.\u0663 lacks iterative scan; upgrade to pgvector 0.8.0+", true},
		{"not a version", "dev", "pgvector dev lacks iterative scan; upgrade to pgvector 0.8.0+", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.reason, vectorUnavailableReason(tc.halfvec, tc.version))
		})
	}
}
