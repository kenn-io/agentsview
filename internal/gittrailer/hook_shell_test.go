package gittrailer

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsShellScript(t *testing.T) {
	t.Parallel()
	for script, want := range map[string]bool{
		"#!/bin/sh\necho hi\n":                    true,
		"#!/bin/bash -e\r\necho hi\r\n":           true,
		"#! /usr/bin/env bash\n":                  true,
		"#!/usr/bin/env -S LC_ALL=C bash -e\n":    true,
		"#!C:/Program/Git/bin/sh.exe\n":           true,
		"echo no interpreter line\n":              true,
		"":                                        true,
		"#!/usr/bin/env python3\nimport sys\n":    false,
		"#!/usr/bin/python3 -u\n":                 false,
		"#!/usr/bin/env -S node --no-warnings\n":  false,
		"#!/usr/bin/env fish\n":                   false,
		"#!\n":                                    false,
		"\x7fELF\x02\x01\x01\x00\x00\x00compiled": false,
	} {
		assert.Equal(t, want, isShellScript([]byte(script)), "%q", script)
	}
}
