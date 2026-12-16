package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFxLegacyCertifierDoesNotRetainHistory(t *testing.T) {
	cert := newFxCertifier()
	event := fxEvent{ToolResult: &fxToolResult{ID: "read", Name: "read_file"}}
	cert.observe(&event)
	assert.Empty(t, cert.log, "legacy parsing never rolls back")
}
