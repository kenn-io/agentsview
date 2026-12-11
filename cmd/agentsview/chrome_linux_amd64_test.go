//go:build linux && amd64

package main

import "golang.org/x/sys/unix"

const chromeTestAuditArch = unix.AUDIT_ARCH_X86_64
