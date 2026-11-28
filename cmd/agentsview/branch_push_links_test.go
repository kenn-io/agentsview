package main

import (
	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/config"
	"testing"
)

func TestBranchPushLinksDisabled(t *testing.T) {
	assert.Nil(t, branchPushLinksJob(config.Config{}, nil, nil))
	assert.Nil(t, branchPushLinksJob(config.Config{ResolvePushLinks: true, NoSync: true}, nil, nil))
}
