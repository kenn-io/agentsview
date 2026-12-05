package remotesync

import (
	"context"

	syncpkg "go.kenn.io/agentsview/internal/sync"
)

func serialize(ctx context.Context, work func() error) error {
	release, err := syncpkg.HoldWriteTurn(ctx)
	if err != nil {
		return err
	}
	defer release()
	return work()
}
