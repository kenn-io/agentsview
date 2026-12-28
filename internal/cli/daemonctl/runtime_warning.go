package daemonctl

import (
	"fmt"
	"io"
	"log"

	"go.kenn.io/agentsview/internal/cli/runtimestate"
)

var (
	WriteDaemonRuntimeWithAuthAndNoSync = runtimestate.WriteDaemonRuntimeWithAuthAndNoSync
	WriteDaemonRuntimeWithAuth          = runtimestate.WriteDaemonRuntimeWithAuth
)

func warnRuntimeRecordWrite(
	out io.Writer, err error, context, remedy string,
) {
	warning := fmt.Sprintf(
		"warning: could not write daemon runtime record: %v (%s)",
		err, context,
	)
	log.Print(warning)
	fmt.Fprintln(out, warning)
	if remedy != "" {
		log.Print(remedy)
		fmt.Fprintln(out, remedy)
	}
}

func ReportRuntimeRecordWrite(
	out io.Writer, err error, context, remedy string,
) {
	if err == nil {
		return
	}
	warnRuntimeRecordWrite(out, err, context, remedy)
}
