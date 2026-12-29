package imagetext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"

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
	install   func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error)
	endpoint  func(context.Context, embedlocal.Options) (string, error)
	installed *embedlocal.Installation
	logged    map[string]bool
}

func NewLocalReader() *LocalReader {
	return &LocalReader{install: embedlocal.Install, endpoint: embedlocal.Endpoint, logged: make(map[string]bool)}
}

func (*LocalReader) Identity() ocr.Identity {
	return ocr.Identity{Provider: "kennembed", Model: embedassets.OCRModel, Revision: embedassets.OCRRevision, Fingerprint: embedclient.OCRProcessor}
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
		dir, err := embedlocal.DefaultDir()
		if err != nil {
			return ocr.Result{}, r.unavailable(ctx, errReaderNotReady, "install", err)
		}
		installed, err := r.install(ctx, embedlocal.InstallOptions{
			DataDir: filepath.Join(dir, "ocr"), Model: embedlocal.OCRModel,
			Confirm: func(ctx context.Context, size int64) (bool, error) {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				message := fmt.Sprintf("image text: downloading about %d MB for local OCR", size/1_000_000)
				if !r.logged[message] {
					log.Print(message)
					r.logged[message] = true
				}
				return true, nil
			},
		})
		if err != nil {
			return ocr.Result{}, r.unavailable(ctx, errReaderNotReady, "install", err)
		}
		r.installed = &installed
	}
	// The port can change between images when the server restarts.
	endpoint, err := r.endpoint(ctx, embedlocal.Options{
		DataDir: r.installed.DataDir, Executable: r.installed.Executable, Model: embedlocal.OCRModel,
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
	text, err := embedclient.ReadImage(readCtx, endpoint, data)
	if ctx.Err() != nil {
		return ocr.Result{}, ctx.Err()
	}
	if err != nil {
		api, _ := errors.AsType[*embedclient.APIError](err)
		transport, _ := errors.AsType[*embedclient.TransportError](err)
		switch {
		case api != nil && api.StatusCode == http.StatusFailedDependency:
			return ocr.Result{}, r.unavailable(ctx, errReaderNotReady, "model load", err)
		case transport != nil && readCtx.Err() == nil && !transport.Timeout():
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
