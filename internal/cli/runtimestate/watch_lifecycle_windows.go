//go:build windows

package runtimestate

import (
	"context"
	"errors"
)

func InstallReplicaWatchLifecycle(
	_, _, _ string,
) (<-chan struct{}, func(), error) {
	return nil, func() {}, nil
}

func NotifyReplicaWatchLifecycle(
	context.Context, string, string, string,
) error {
	return errors.New(
		"hosted contributor lifecycle notification is unavailable on Windows",
	)
}

func ReplicaWatchRunningVersion(
	_, _, _ string, _ bool,
) (string, bool) {
	return "", false
}
