package daemonctl

import (
	"context"
	"fmt"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
)

func AcquireServeDaemonOwnerLock(ctx context.Context, cfg config.Config) (func(), error) {
	if err := RejectLiveWritableDaemonBeforeDirectWrite(ctx, cfg); err != nil {
		return nil, err
	}
	dataDir := runtimestate.WriteLockDataDir(cfg)
	release, acquired, err := runtimestate.TryAcquireDaemonOwnerLock(ctx, dataDir)
	if err != nil {
		return nil, err
	}
	if acquired {
		return release, nil
	}
	if err := RejectLiveWritableDaemonBeforeDirectWrite(ctx, cfg); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf(
		"daemon owner lock %s is held by another writable agentsview daemon; "+
			"refusing to write directly. Retry through the daemon or run "+
			"`agentsview daemon stop` first",
		runtimestate.DaemonOwnerLockPath(dataDir),
	)
}

// FinishServeWriteOwnership tears down the daemon's SQLite writer, runtime
// record, and lifetime owner lock in order. RemoveDaemonRuntime runs before
// releasing daemon.lock.owner so another process can never observe the record
// on disk with the owner lock already free while this daemon is still alive.
// If database.Close fails, both locks and the runtime record remain held until
// process exit while the surviving SQLite connection stays open.
func FinishServeWriteOwnership(
	database *archivedb.DB,
	writeLock *runtimestate.WriteOwnerLock,
	runtimeRecordDataDir string,
	releaseOwnerLock func(),
) {
	if !closeWriteDBResult(database, writeLock) {
		return
	}
	if runtimeRecordDataDir != "" {
		runtimestate.RemoveDaemonRuntime(runtimeRecordDataDir)
	}
	if releaseOwnerLock != nil {
		releaseOwnerLock()
	}
}
