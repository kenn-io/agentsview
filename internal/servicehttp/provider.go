package servicehttp

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
	"uuid"

	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/processtree"
)

const providerMessageLimit = 16 << 10

type providerEnvelope struct {
	Version   int       `json:"version"`
	Operation string    `json:"operation"`
	RequestID uuid.UUID `json:"request_id"`
}

type providerRequest struct {
	providerEnvelope
	Endpoint           string    `json:"endpoint"`
	PreviousRequestID  uuid.UUID `json:"previous_request_id,omitzero"`
	CredentialID       uuid.UUID `json:"credential_id,omitzero"`
	ExpectedGeneration int64     `json:"expected_generation,omitzero"`
}

type providerResponse struct {
	providerEnvelope
	Status       string    `json:"status"`
	Endpoint     string    `json:"endpoint"`
	CredentialID uuid.UUID `json:"credential_id"`
	Generation   int64     `json:"credential_generation"`
	IssuedAt     time.Time `json:"issued_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	Credential   struct {
		Type  string `json:"type"`
		Token string `json:"token"`
	} `json:"credential"`
}

var errProviderResponse = errors.New("credential provider returned an invalid response")

func decodeProviderResponse(data []byte, req providerRequest) (providerResponse, error) {
	var resp providerResponse
	if err := json.Unmarshal(data, &resp, json.RejectUnknownMembers(true)); err != nil || resp.Status != "ready" {
		var refusal struct {
			providerEnvelope
			Status string `json:"status"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(data, &refusal, json.RejectUnknownMembers(true)); err == nil && refusal.providerEnvelope == req.providerEnvelope {
			switch refusal.Status + "/" + refusal.Reason {
			case "sign_in_required/no_current_sign_in", "approval_required/account_approval_required",
				"denied/delegation_inactive", "denied/delegation_expired",
				"conflict/generation_changed", "unavailable/authority_unavailable":
				return providerResponse{}, fmt.Errorf("credential provider: %s", refusal.Status)
			}
		}
		return providerResponse{}, errProviderResponse
	}
	if resp.providerEnvelope != req.providerEnvelope || resp.Endpoint != req.Endpoint ||
		resp.CredentialID == uuid.Nil() || resp.CredentialID == req.CredentialID ||
		resp.Generation <= req.ExpectedGeneration || resp.IssuedAt.IsZero() || !resp.ExpiresAt.After(resp.IssuedAt) ||
		resp.Credential.Type != "bearer" || resp.Credential.Token == "" ||
		strings.ContainsFunc(resp.Credential.Token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return providerResponse{}, errProviderResponse
	}
	return resp, nil
}

type providerOutput []byte

func (out *providerOutput) Write(p []byte) (int, error) {
	if len(*out)+len(p) > providerMessageLimit {
		return 0, io.ErrShortWrite
	}
	*out = append(*out, p...)
	return len(p), nil
}

func exchangeCredential(ctx context.Context, argv []string, req providerRequest) (providerResponse, error) {
	data, err := json.Marshal(req)
	if err != nil || len(data) > providerMessageLimit {
		return providerResponse{}, errors.New("invalid or oversized credential provider request")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := consolewindow.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = bytes.NewReader(data)
	var output providerOutput
	cmd.Stdout = &output
	// Never include process errors, stderr, stdout or JSON parser errors in a diagnostic.
	err = processtree.Run(ctx, cmd, processtree.Options{})
	if ctx.Err() != nil {
		return providerResponse{}, fmt.Errorf("credential provider: %w", ctx.Err())
	}
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 2 {
			return providerResponse{}, errors.New("credential provider rejected its input")
		}
		return providerResponse{}, errors.New("credential provider failed")
	}
	return decodeProviderResponse(output, req)
}

// Each server has one in-memory authorization shared by its probe and all
// subsequent calls. A waiting MCP call can cancel independently of the helper.
type credentialProvider struct {
	argv     []string
	endpoint string
	busy     chan struct{}
	held     *providerLease
}

type providerLease struct {
	providerResponse
	started  time.Time
	rejected atomic.Bool
}

func (p *providerLease) usable(now time.Time) bool {
	if p == nil || p.rejected.Load() {
		return false
	}
	lifetime := p.ExpiresAt.Sub(p.IssuedAt)
	renewAfter := lifetime - min(30*time.Second, lifetime/2)
	// The monotonic clock can pause during suspend. Also count wall time,
	// without requiring the client and issuer clocks to agree.
	elapsed := max(now.Sub(p.started), now.Round(0).Sub(p.started.Round(0)))
	return elapsed < renewAfter
}

func (p *credentialProvider) credential(ctx context.Context) (*providerLease, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case p.busy <- struct{}{}:
	}
	defer func() { <-p.busy }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	started := time.Now()
	if p.held.usable(started) {
		return p.held, nil
	}
	req := providerRequest{
		Version: 1, Operation: "authorize", RequestID: uuid.New(),
		Endpoint: p.endpoint,
	}
	if p.held != nil {
		req.Operation = "renew"
		req.PreviousRequestID = p.held.RequestID
		req.CredentialID = p.held.CredentialID
		req.ExpectedGeneration = p.held.Generation
	}
	p.held = nil
	resp, err := exchangeCredential(ctx, p.argv, req)
	if err != nil {
		return nil, err
	}
	p.held = &providerLease{providerResponse: resp, started: started}
	if !p.held.usable(time.Now()) {
		p.held.rejected.Store(true)
		return nil, errors.New("credential expired during provider exchange")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return p.held, nil
}
