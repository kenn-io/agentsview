package imagetext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/glmocr"
	"go.kenn.io/docbank/document/ocr"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/kit/embedmodel"
)

var (
	errReaderNotReady = errors.New("local reader not ready")
	errReaderLost     = errors.New("local reader disconnected")
)

// LocalReader belongs to one daemon job, which processes images serially.
type LocalReader struct {
	mu          sync.Mutex
	downloading atomic.Int64
	inspect     func(context.Context, embedlocal.Options) (embedlocal.Status, error)
	model       string
	recommend   func(context.Context) (string, error)
	install     func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error)
	endpoint    func(context.Context, embedlocal.Options) (string, error)
	installed   *embedlocal.Installation
	logged      map[string]bool
}

func NewLocalReader() *LocalReader {
	return &LocalReader{inspect: embedlocal.Inspect, recommend: embedlocal.RecommendedOCRModel, install: embedlocal.Install, endpoint: embedlocal.Endpoint, logged: make(map[string]bool)}
}

func (r *LocalReader) choose(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.model != "" {
		return nil
	}
	model, err := r.recommend(ctx)
	if err != nil {
		return err
	}
	r.model = model
	return nil
}

func (r *LocalReader) Identity() ocr.Identity {
	revision := embedassets.OCRRevision
	if r.model == embedassets.TinyOCRModel {
		revision = embedassets.TinyOCRRevision
	}
	return ocr.Identity{Provider: "kennembed", Model: r.model, Revision: revision, Fingerprint: embedclient.ImageReader{Model: r.model}.Processor()}
}

func (r *LocalReader) unavailable(ctx context.Context, kind error, cause string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if restart, ok := errors.AsType[*embedlocal.RestartRequiredError](err); ok {
		cause = restart.Error()
	}
	if !r.logged[cause] {
		log.Printf("image text: %v: %v", kind, err)
		r.logged[cause] = true
	}
	return fmt.Errorf("%w: %w", kind, err)
}

func (r *LocalReader) Process(ctx context.Context, source ocr.Source) (ocr.Result, error) {
	defer source.Content.Close()
	if source.MediaType != "image/png" && source.MediaType != "image/jpeg" {
		return ocr.Result{}, &ocr.ProviderError{Kind: ocr.ErrorInvalidInput, Cause: embedmodel.ErrUnsupportedContent}
	}
	// Give OCR its own server so long reads don't block meaning search.
	if r.installed == nil {
		dir, err := r.dir()
		if err != nil {
			return ocr.Result{}, r.unavailable(ctx, errReaderNotReady, "install", err)
		}
		installed, err := r.install(ctx, embedlocal.InstallOptions{
			DataDir: dir, Model: r.model,
			Confirm: func(_ context.Context, size int64) (bool, error) {
				r.downloading.Add(size)
				message := fmt.Sprintf("image text: downloading about %d MB for local OCR", size/1_000_000)
				if !r.logged[message] {
					log.Print(message)
					r.logged[message] = true
				}
				return true, nil
			},
		})
		r.downloading.Store(0)
		if err != nil {
			return ocr.Result{}, r.unavailable(ctx, errReaderNotReady, "install", err)
		}
		r.installed = &installed
	}
	// The port can change between images when the server restarts.
	endpoint, err := r.endpoint(ctx, embedlocal.Options{
		DataDir: r.installed.DataDir, Executable: r.installed.Executable, Model: r.model, EphemeralPort: true,
	})
	if err != nil {
		return ocr.Result{}, r.unavailable(ctx, errReaderNotReady, "endpoint", err)
	}
	data, err := io.ReadAll(source.Content)
	if err != nil {
		return ocr.Result{}, err
	}
	readCtx, cancel := context.WithTimeout(ctx, glmocr.DefaultTimeout)
	defer cancel()
	text, err := embedclient.ReadImageWith(readCtx, embedclient.ImageReader{BaseURL: endpoint, Model: r.model}, data)
	if err != nil {
		api, _ := errors.AsType[*embedclient.APIError](err)
		transport, _ := errors.AsType[*embedclient.TransportError](err)
		switch {
		case api != nil && api.StatusCode == http.StatusFailedDependency:
			return ocr.Result{}, r.unavailable(ctx, errReaderNotReady, "model load", err)
		case transport != nil && readCtx.Err() == nil:
			return ocr.Result{}, r.unavailable(ctx, errReaderLost, "connection", err)
		case errors.Is(err, embedmodel.ErrUnsupportedContent), errors.Is(err, embedclient.ErrIncompleteOCR),
			api != nil && (api.StatusCode == http.StatusBadRequest || api.StatusCode == http.StatusRequestEntityTooLarge):
			return ocr.Result{}, &ocr.ProviderError{Kind: ocr.ErrorInvalidInput, Cause: err}
		default:
			return ocr.Result{}, err
		}
	}
	clear(r.logged)
	return ocr.Result{Identity: r.Identity(), Document: document.NormalizedDocument{Units: []document.NormalizedUnit{{Text: text}}}}, nil
}

func (r *LocalReader) dir() (string, error) {
	dir, err := embedlocal.DefaultDir()
	if err != nil {
		return "", err
	}
	folder := "ocr"
	// An earlier build's server in "ocr" can still be running without tiny.
	if r.model == embedassets.TinyOCRModel {
		folder = "ocr-tiny"
	}
	return filepath.Join(dir, folder), nil
}

func (r *LocalReader) Offer(ctx context.Context) (bool, int64, error) {
	if err := r.choose(ctx); err != nil {
		return false, 0, err
	}
	dir, err := r.dir()
	if err != nil {
		return false, 0, err
	}
	status, err := r.inspect(ctx, embedlocal.Options{DataDir: dir, Model: r.model})
	if err != nil {
		return false, 0, err
	}
	tiny := r.model == embedassets.TinyOCRModel
	if pack, ok := embedassets.GPUPackByName(embedassets.PackLlamaCUDA, runtime.GOOS, runtime.GOARCH); ok && !tiny {
		status.DownloadBytes += pack.TotalSize()
	}
	return tiny, status.DownloadBytes, nil
}
