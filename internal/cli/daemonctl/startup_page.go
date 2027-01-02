package daemonctl

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"html/template"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/cli/runtimestate"
)

// StartupCode marks every API response sent while the daemon is starting.
// The web app reads it to name the wait instead of reporting a failure.
const StartupCode = "daemon_starting"

// startupPageDrain bounds how long the daemon waits for open startup-page
// requests before the web app takes over the port.
const startupPageDrain = 250 * time.Millisecond

//go:embed startup_page.html
var startupPageHTML string

var startupPageTemplate = template.Must(template.New("startup").Parse(startupPageHTML))

type startupResponse struct {
	Code           string `json:"code"`
	Error          string `json:"error"`
	Step           string `json:"step"`
	ElapsedSeconds int    `json:"elapsed_seconds"`
}

// ServeStartupPage answers on the serve port while the daemon opens its
// archive, which can take minutes after an update. Browsers get a page naming
// the current step, and API clients get the same as a 503. It carries no
// archive data, so it needs no sign-in.
//
// The returned function stops the page and leaves listener open for the web
// app. Connections that arrive in between wait in the listener's queue.
func ServeStartupPage(
	ctx context.Context, listener net.Listener, progress *runtimestate.StartupStateWriter, now func() time.Time,
) func() {
	tcp, ok := listener.(*net.TCPListener)
	if !ok {
		return func() {}
	}
	srv := &http.Server{
		Handler:           startupHandler(progress, now),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	// A kept-alive connection would stay with this server after the handoff.
	srv.SetKeepAlivesEnabled(false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(borrowedListener{tcp}); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("startup page: %v", err)
		}
	}()
	return sync.OnceFunc(func() {
		drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startupPageDrain)
		defer cancel()
		_ = srv.Shutdown(drainCtx)
		<-done
		_ = srv.Close()
		if err := tcp.SetDeadline(time.Time{}); err != nil {
			log.Printf("startup page: handing over the port: %v", err)
		}
	})
}

// borrowedListener lets one server stop accepting without closing the port.
type borrowedListener struct{ *net.TCPListener }

// Close wakes a blocked Accept. The port stays bound for the next server.
func (l borrowedListener) Close() error { return l.SetDeadline(time.Unix(1, 0)) }

func startupHandler(progress *runtimestate.StartupStateWriter, now func() time.Time) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step, since := progress.Step()
		body := startupResponse{
			Code: StartupCode, Error: "AgentsView is starting: " + step, Step: step,
			ElapsedSeconds: int(max(now().Sub(since), 0).Seconds()),
		}
		var out bytes.Buffer
		header := w.Header()
		header.Set("Cache-Control", "no-store")
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			header.Set("Content-Type", "text/html; charset=utf-8")
			header.Set("X-Frame-Options", "DENY")
			header.Set("Content-Security-Policy",
				"default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
			if err := startupPageTemplate.Execute(&out, body); err != nil {
				log.Printf("startup page: %v", err)
			}
		} else {
			header.Set("Content-Type", "application/json")
			if err := json.MarshalWrite(&out, body); err != nil {
				log.Printf("startup page: %v", err)
			}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write(out.Bytes())
	})
}
