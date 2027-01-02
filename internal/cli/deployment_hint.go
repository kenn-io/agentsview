package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/config"
)

// DeploymentPermissionHint tells a container operator how to resolve a file
// that the container user may not access. It returns "" for other errors.
func DeploymentPermissionHint(err error) string {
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
			"with your volume name (see `docker volume ls`) or host directory as VOLUME; %[3]s", uid, gid, docs)
	}
	return fmt.Sprintf("this container runs as %d:%d; start it with `--user UID:GID` of the account "+
		"that owns the file (`user:` in Docker Compose) and make that account own /data, "+
		"or let this user read the file; %s", uid, gid, docs)
}
