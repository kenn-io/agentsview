package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestServeCommandHasLifecycleSubcommands(t *testing.T) {
	cmd := newServeCommand()
	names := map[string]bool{}
	for _, sub := range cmd.Commands() {
		names[sub.Name()] = true
	}
	assert.True(t, names["status"], "serve must expose a status subcommand")
	assert.True(t, names["stop"], "serve must expose a stop subcommand")
	assert.True(t, names["restart"], "serve must expose a restart subcommand")
}
