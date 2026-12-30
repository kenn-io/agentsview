package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// errSessionReadable stops session discovery at the first readable session.
var errSessionReadable = errors.New("session is readable")

type streamingProvider interface {
	parser.Provider
	parser.StreamingDiscoverer
}

// checkDeploymentSessionAccess rejects a session directory whose sessions this
// process may not read. A container user that does not own the mounted sessions
// would otherwise start and show an empty archive. One readable session is
// enough to pass; sync reports the others by itself. It checks nothing unless
// AGENTSVIEW_MODE is set.
func checkDeploymentSessionAccess(ctx context.Context, cfg config.Config) error {
	if _, set, err := config.DeploymentMode(); err != nil || !set {
		return err
	}
	for _, factory := range providers.Local(cfg.ProviderMetadata, cfg.AgentDisabled) {
		agent := factory.Definition().Type
		for _, dir := range cfg.ResolveDirs(agent) {
			if strings.HasPrefix(dir, "s3://") {
				continue
			}
			provider, ok := factory.NewProvider(parser.ProviderConfig{Roots: []string{dir}}).(streamingProvider)
			if !ok {
				continue // only agents without session files, such as chat imports
			}
			err := checkReadableSession(ctx, provider, dir, cfg.IsUserConfigured(agent))
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return fmt.Errorf("cannot read any %s sessions in %s: %w", agent, dir, err)
			}
		}
	}
	return nil
}

// checkReadableSession returns a permission error that the provider met in dir
// unless one of its sessions opens. Discovery decides what counts as a session,
// so unrelated files neither pass nor fail the check. Other errors, such as a
// missing dir, are left to sync.
func checkReadableSession(ctx context.Context, provider streamingProvider, dir string, configured bool) error {
	var denied error
	check := func(source parser.SourceRef) error {
		file, err := os.Open(sourcefile.ProviderDiscoveredPath(source))
		if err == nil {
			_ = file.Close()
		}
		// The path of a session inside a database does not exist, but discovery
		// has read that database.
		if !errors.Is(err, fs.ErrPermission) {
			return errSessionReadable
		}
		if denied == nil {
			denied = err
		}
		return nil
	}
	err := provider.DiscoverEach(ctx, check)
	if errors.Is(err, errSessionReadable) {
		return nil
	}
	if err != nil {
		// Some providers stop streaming at the first error, while Discover
		// skips what it cannot read. The first error is reported below.
		sources, _ := provider.Discover(ctx)
		if slices.ContainsFunc(sources, func(source parser.SourceRef) bool { return check(source) != nil }) {
			return nil
		}
	}
	if denied != nil {
		return denied
	}
	if _, permErr, _ := parser.SplitDiscoveryPermissionErrors(err); permErr != nil {
		if errors.Is(permErr, fs.ErrPermission) {
			return permErr
		}
		// SQLite reports a denied open without a path error.
		return fmt.Errorf("%w (%w)", &fs.PathError{Op: "read", Path: dir, Err: fs.ErrPermission}, permErr)
	}
	return lockedDirectory(ctx, dir, configured)
}

// lockedDirectory returns the permission error of a directory at root that
// this process cannot list, because some providers report no sessions there
// and no error. It looks below root only if the user chose root for the agent.
// A default root can hold unrelated directories: Docker sets HOME=/ for a user
// without a passwd entry, which makes /agents, the parent of the image's
// mounts, one agent's default.
func lockedDirectory(ctx context.Context, root string, configured bool) error {
	return filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, fs.ErrPermission) {
			return err
		}
		if path != root && !configured {
			return fs.SkipAll
		}
		return nil
	})
}
