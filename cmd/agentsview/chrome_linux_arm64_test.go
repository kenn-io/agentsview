//go:build linux && arm64

package main

import "golang.org/x/sys/unix"

const chromeTestAuditArch = unix.AUDIT_ARCH_AARCH64
