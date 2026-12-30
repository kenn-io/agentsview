package imagetext

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/docbank/document/glmocr"
	"go.kenn.io/docbank/document/ocr"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal/embedassets"
)

type Manager struct {
	DB          *db.DB
	Client      ocr.Processor
	Processor   string
	OnBattery   func() bool
	mu          sync.Mutex
	first, last time.Time
	timed       int64
	result      error
}

// passBudget bounds when a pass starts requests; the reader's timeout bounds the one in flight.
var passBudget = 2 * time.Minute

const pageSize = 20

type ImageTextStatus struct {
	Enabled         bool   `json:"enabled"`
	Paused          bool   `json:"paused"`
	Configured      bool   `json:"configured"`
	Tiny            bool   `json:"tiny"`
	DownloadBytes   int64  `json:"download_bytes"`
	Scanning        bool   `json:"scanning"`
	Left            int    `json:"left"`
	WaitingForPower bool   `json:"waiting_for_power"`
	ETAMilliseconds int64  `json:"eta_milliseconds"`
	Error           string `json:"error"`
}

func (m *Manager) reader(ctx context.Context) (ocr.Identity, bool, error) {
	if reader, ok := m.Client.(*LocalReader); ok {
		if err := reader.choose(ctx); err != nil {
			return ocr.Identity{}, false, err
		}
	}
	identity := m.Client.Identity()
	if m.Processor != "" {
		identity.Fingerprint = m.Processor
	}
	// Tiny is less accurate, so it keeps any text another reader found.
	tiny := identity.Fingerprint == (embedclient.ImageReader{Model: embedassets.TinyOCRModel}).Processor()
	return identity, tiny, nil
}

func (m *Manager) Status(ctx context.Context) (ImageTextStatus, error) {
	identity, tiny, err := m.reader(ctx)
	if err != nil {
		return ImageTextStatus{}, err
	}
	s := ImageTextStatus{Enabled: true}
	if r, ok := m.Client.(*LocalReader); ok {
		s.DownloadBytes = r.downloading.Load()
	}
	s.Left, s.Scanning, err = m.DB.CountPendingImageText(ctx, identity.Fingerprint, tiny)
	m.mu.Lock()
	defer m.mu.Unlock()
	if (s.Left > 0 || s.Scanning) && m.result != nil {
		if errors.Is(m.result, errBattery) {
			s.WaitingForPower = true
		} else {
			s.Error = m.readErrorMessage()
		}
	}
	if m.timed >= 5 {
		s.ETAMilliseconds = m.last.Sub(m.first).Milliseconds() * int64(s.Left) / m.timed
	}
	return s, err
}

func (m *Manager) readErrorMessage() string {
	_, configured := m.Client.(*glmocr.Client)
	_, requestFailed := errors.AsType[*url.Error](m.result)
	if errors.Is(m.result, errReaderLost) || (configured && requestFailed) {
		return "Couldn't reach the model server."
	}
	return m.result.Error()
}

var (
	errBattery    = errors.New("waiting for power")
	errPassBudget = errors.New("image text pass budget exhausted")
)

func (m *Manager) Run(ctx context.Context) error {
	err := m.pass(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil {
		m.result = nil
	} else if err != nil {
		m.result = err
	}
	if errors.Is(err, errPassBudget) && ctx.Err() == nil {
		// Include the gap between budget-limited passes in the estimate.
		m.result = nil
		return nil
	}
	m.first, m.last, m.timed = time.Time{}, time.Time{}, 0
	if errors.Is(err, errBattery) || errors.Is(err, errReaderNotReady) || errors.Is(err, errReaderLost) {
		return nil
	}
	return err
}

func (m *Manager) pass(ctx context.Context) error {
	if err := m.DB.BackfillImageTextOccurrences(ctx); err != nil {
		return err
	}
	identity, skipWithText, err := m.reader(ctx)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(passBudget)
	cutoff := time.Now()
	for {
		pending, newest, err := m.DB.PendingImageText(ctx, identity.Fingerprint, cutoff, pageSize, skipWithText)
		if err != nil || len(pending) == 0 {
			return err
		}
		for i, hash := range pending {
			if time.Since(newest[i]) > 24*time.Hour && m.OnBattery != nil && m.OnBattery() {
				return errBattery
			}
			if !time.Now().Before(deadline) {
				return errPassBudget
			}
			if err := m.processImage(ctx, identity, hash); err != nil {
				return err
			}
		}
	}
}

func (m *Manager) processImage(ctx context.Context, identity ocr.Identity, hash string) error {
	ids, err := m.DB.ImageTextSources(ctx, hash)
	if err != nil {
		return err
	}
	lastErr := errors.New("no retained source")
	for _, id := range ids {
		item, err := m.DB.ImageTextSource(ctx, hash, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		var body []byte
		if item.MessageID != 0 {
			body, err = db.ReadPromptImage(ctx, item.Content, item.Index, m.DB.AssetsDir(), glmocr.MaxDocumentBytes)
		} else {
			body, err = db.ReadRetainedImage(ctx, item.Content, item.Index, m.DB.AssetsDir(), glmocr.MaxDocumentBytes)
		}
		if errors.Is(err, db.ErrImageTooLarge) {
			log.Printf("image text: skipping %s: %v", hash, err)
			return m.DB.SaveImageText(ctx, hash, identity, "", false)
		}
		sum := sha256.Sum256(body)
		if err != nil || hex.EncodeToString(sum[:]) != hash {
			if err == nil {
				err = errors.New("content hash mismatch")
			}
			lastErr = err
			continue
		}
		mediaType := http.DetectContentType(body)
		if !strings.HasPrefix(mediaType, "image/") {
			return m.DB.SaveImageText(ctx, hash, identity, "", false)
		}
		source, err := ocr.NewSource(io.NopCloser(bytes.NewReader(body)), mediaType, int64(len(body)), hash)
		if err != nil {
			return err
		}
		result, err := m.Client.Process(ctx, source)
		if err != nil {
			if errors.Is(err, errReaderNotReady) {
				return err
			}
			if ocr.ErrorKindOf(err) == ocr.ErrorInvalidInput {
				return m.DB.SaveImageText(ctx, hash, identity, "", false)
			}
			if saveErr := m.DB.SaveImageText(ctx, hash, identity, "", true); saveErr != nil {
				return saveErr
			}
			return err
		}
		m.mu.Lock()
		m.result = nil
		m.last = time.Now()
		if m.first.IsZero() {
			m.first = m.last
		} else {
			m.timed++
		}
		m.mu.Unlock()
		var parts []string
		for _, unit := range result.Document.Units {
			parts = append(parts, unit.Text)
		}
		return m.DB.SaveImageText(ctx, hash, identity, strings.TrimSpace(strings.Join(parts, "\n")), false)
	}
	log.Printf("image text: no readable copy of %s (%v); retrying with backoff", hash, lastErr)
	return m.DB.SaveImageText(ctx, hash, identity, "", true)
}

// ProcessorKey includes the output policy while excluding the service address.
func ProcessorKey(policy glmocr.Policy) (string, error) {
	values := policy.Values()
	canonical, err := glmocr.NewPolicy(glmocr.PolicyConfig{
		Endpoint: glmocr.DefaultEndpoint, Model: values.Model, ServedModel: values.ServedModel,
		ModelRevision: values.ModelRevision, SDKRevision: values.SDKRevision,
		LayoutModel: values.LayoutModel, LayoutRevision: values.LayoutRevision,
		MaxDocumentBytes: values.MaxDocumentBytes, MaxResponseBytes: values.MaxResponseBytes,
		MaxUnits: values.MaxUnits, NormalizePolicy: policy.NormalizePolicy(),
	})
	if err != nil {
		return "", fmt.Errorf("build OCR policy: %w", err)
	}
	return canonical.Fingerprint(), nil
}
