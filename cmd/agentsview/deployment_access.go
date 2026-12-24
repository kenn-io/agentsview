package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

// checkDeploymentSessionAccess rejects a configured session directory whose
// files this process may not read. A container user that does not own the
// mounted sessions would otherwise start and show an empty archive. One
// readable file is enough to pass; sync reports the others by itself. It
// checks nothing unless AGENTSVIEW_MODE is set.
func checkDeploymentSessionAccess(ctx context.Context, cfg config.Config) error {
	if _, set, err := config.DeploymentMode(); err != nil || !set {
		return err
	}
	for _, def := range parser.Registry {
		if !cfg.IsUserConfigured(def.Type) || cfg.AgentDisabled(def.Type) {
			continue
		}
		for _, dir := range cfg.ResolveDirs(def.Type) {
			if err := checkReadableFile(ctx, dir); err != nil {
				return fmt.Errorf("cannot read any %s sessions in %s: %w", def.Type, dir, err)
			}
		}
	}
	return nil
}

// checkReadableFile returns the first permission error under dir unless some
// regular file there opens. Other errors, such as a missing dir, are left to
// sync.
func checkReadableFile(ctx context.Context, dir string) error {
	var denied error
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			if !entry.Type().IsRegular() {
				return nil
			}
			var file *os.File
			if file, err = os.Open(path); err == nil {
				denied = nil
				_ = file.Close()
				return fs.SkipAll
			}
		}
		if denied == nil && errors.Is(err, fs.ErrPermission) {
			denied = err
		}
		return nil
	})
	if err != nil {
		return err
	}
	return denied
}

// deploymentPermissionHint tells a container operator how to resolve a file
// that the container user may not access. It returns "" for other errors.
func deploymentPermissionHint(err error) string {
	pathErr, ok := errors.AsType[*fs.PathError](err)
	if !ok || !errors.Is(pathErr, fs.ErrPermission) {
		return ""
	}
	uid, gid := os.Getuid(), os.Getgid()
	if _, set, modeErr := config.DeploymentMode(); modeErr != nil || !set || uid < 0 {
		return ""
	}
	const docs = "see https://agentsview.io/docs/configuration/#container-user"
	dataDir := os.Getenv("AGENTSVIEW_DATA_DIR")
	if dataDir != "" && strings.HasPrefix(pathErr.Path+"/", filepath.Clean(dataDir)+"/") {
		return fmt.Sprintf("this container runs as %[1]d:%[2]d and cannot use a data volume that another user owns; "+
			"stop it and run `docker run --rm -v VOLUME:/data debian:stable-slim chown -R %[1]d:%[2]d /data` "+
			"with your volume name or host directory as VOLUME; %[3]s", uid, gid, docs)
	}
	return fmt.Sprintf("this container runs as %d:%d; start it with `--user UID:GID` of the account "+
		"that owns the file, or let this user read it; %s", uid, gid, docs)
}
