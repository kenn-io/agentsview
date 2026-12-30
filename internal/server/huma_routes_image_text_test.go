package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/imagetext"
)

type fakeImageText struct {
	paused             bool
	statusErr, saveErr error
}

func (f *fakeImageText) Status(context.Context) (imagetext.ImageTextStatus, error) {
	return imagetext.ImageTextStatus{Enabled: true, Paused: f.paused}, f.statusErr
}

func (f *fakeImageText) SetPaused(paused bool) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.paused = paused
	return nil
}

func TestImageTextSettings(t *testing.T) {
	t.Parallel()
	const path = "/api/v1/image-text"
	s := testServer(t, 0)
	body := map[string]bool{"paused": true}
	assertRecorderStatus(t, serveGet(t, s, path), http.StatusNotImplemented)
	assertRecorderStatus(t, serveJSON(t, s.Handler(), http.MethodPut, path, body), http.StatusNotImplemented)
	f := &fakeImageText{}
	s = testServer(t, 0, WithImageTextRuntime(f))
	w := serveJSON(t, s.Handler(), http.MethodPut, path, body)
	assertRecorderStatus(t, w, http.StatusOK)
	require.True(t, f.paused)
	require.Contains(t, w.Body.String(), `"paused":true`)
	f.statusErr = ErrImageTextUnavailable
	assertRecorderStatus(t, serveGet(t, s, path), http.StatusNotImplemented)
	f.statusErr = nil
	f.saveErr = ErrImageTextUnavailable
	assertRecorderStatus(t, serveJSON(t, s.Handler(), http.MethodPut, path, body), http.StatusNotImplemented)
}
