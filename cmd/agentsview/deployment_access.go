package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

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
