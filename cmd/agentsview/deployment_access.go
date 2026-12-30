package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// errSessionReadable stops session discovery at the first readable session.
var errSessionReadable = errors.New("session is readable")

// checkDeploymentSessionAccess rejects a session directory that this process
// may not open. A container user that does not own the mounted sessions would
// otherwise start and show an empty archive. Denied sessions inside a directory
// only write a warning to w: discovery can miss a readable session or meet an
// unrelated locked folder, and that must not stop the other agents. It checks
// nothing unless AGENTSVIEW_MODE is set.
func checkDeploymentSessionAccess(ctx context.Context, cfg config.Config, w io.Writer) error {
	if _, set, err := config.DeploymentMode(); err != nil || !set {
		return err
	}
	for _, factory := range providers.Local(cfg.ProviderMetadata, cfg.AgentDisabled) {
		agent := factory.Definition().Type
		for _, dir := range cfg.ResolveDirs(agent) {
			if isRemoteSourceRoot(dir) {
				continue
			}
			root, err := os.Open(dir)
			if errors.Is(err, fs.ErrPermission) {
				return fmt.Errorf("cannot open the %s session directory: %w", agent, err)
			}
			if err != nil {
				continue // sync reports a missing directory
			}
			_ = root.Close()
			denied := deniedSession(ctx, factory.NewProvider(parser.ProviderConfig{Roots: []string{dir}}))
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if denied != nil {
				hint := cli.DeploymentPermissionHint(&fs.PathError{Op: "read", Path: dir, Err: fs.ErrPermission})
				fmt.Fprintf(w, "warning: cannot read some %s sessions in %s: %v\nhint: %s\n", agent, dir, denied, hint)
			}
		}
	}
	return nil
}

// deniedSession returns a permission error that provider met before it found a
// session that opens. Sync reports the denied sessions of a partly readable
// directory by itself.
func deniedSession(ctx context.Context, provider parser.Provider) error {
	streamer, ok := provider.(parser.StreamingDiscoverer)
	if !ok {
		return nil // an agent without session files, such as a chat import
	}
	var denied error
	err := streamer.DiscoverEach(ctx, func(source parser.SourceRef) error {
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
	})
	if errors.Is(err, errSessionReadable) {
		return nil
	}
	if denied != nil {
		return denied
	}
	_, permErr, _ := parser.SplitDiscoveryPermissionErrors(err)
	// Discovery joins an error for each denied directory. One is enough.
	if pathErr, ok := errors.AsType[*fs.PathError](permErr); ok {
		return pathErr
	}
	return permErr
}
