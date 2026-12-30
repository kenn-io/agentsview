package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// errSessionReadable stops session discovery at the first readable session.
var errSessionReadable = errors.New("session is readable")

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
			provider, ok := factory.NewProvider(parser.ProviderConfig{Roots: []string{dir}}).(parser.StreamingDiscoverer)
			if !ok {
				continue // only agents without session files, such as chat imports
			}
			err := checkReadableSession(ctx, provider, dir)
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
func checkReadableSession(ctx context.Context, provider parser.StreamingDiscoverer, dir string) error {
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
	// Some providers find nothing in a directory that they cannot list.
	root, err := os.Open(dir)
	if err == nil {
		return root.Close()
	}
	if errors.Is(err, fs.ErrPermission) {
		return err
	}
	return nil
}
