package requestsign

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	"go.kenn.io/kit/secretref"
)

// readPrivate reads a signing file under secretref's ownership, permission,
// and parent directory rules; trailing CR/LF is dropped.
func readPrivate(path string) (string, error) {
	secret, err := secretref.Ref{File: path}.Resolve()
	if err != nil {
		return "", fmt.Errorf("reading private signing file failed: %w", err)
	}
	return secret.Value, nil
}

func ReadSecret(path string) ([]byte, error) {
	encoded, err := readPrivate(path)
	if err != nil {
		return nil, err
	}
	secret, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(secret) < 64 {
		return nil, errors.New("signing secret must contain at least 64 base64-decoded bytes")
	}
	return secret, nil
}

type Policy struct {
	ExternalURL string      `json:"external_url"`
	ReplayDB    string      `json:"replay_db"`
	Listen      string      `json:"listen"`
	Keys        []PolicyKey `json:"keys"`
}

type PolicyKey struct {
	ID       string `json:"id"`
	File     string `json:"key_file"`
	Grant    string `json:"grant"`
	DeviceID string `json:"device_id,omitempty"`
}

// ReadPolicy rereads secrets so replacing/removing entries rotates/revokes keys.
// A malformed or unreadable entry denies the entire policy, never a cached key.
func ReadPolicy(file string) (Policy, map[string]Key, error) {
	var policy Policy
	data, err := readPrivate(file)
	if err != nil {
		return policy, nil, err
	}
	d := jsontext.NewDecoder(strings.NewReader(data))
	if err = json.UnmarshalDecode(d, &policy, json.RejectUnknownMembers(true)); err != nil {
		return policy, nil, errors.New("invalid signing policy")
	}
	if _, err = d.ReadValue(); !errors.Is(err, io.EOF) {
		return policy, nil, errors.New("invalid signing policy")
	}
	if _, err = externalBase(policy.ExternalURL); err != nil {
		return policy, nil, err
	}
	if len(policy.Keys) == 0 || len(policy.Keys) > 64 || policy.ReplayDB == "" {
		return policy, nil, errors.New("signing policy requires keys and replay state")
	}
	keys := make(map[string]Key, len(policy.Keys))
	for _, entry := range policy.Keys {
		if !safeID.MatchString(entry.ID) || keys[entry.ID].ID != "" || entry.Grant != "reader" && entry.Grant != "contributor" || entry.Grant == "contributor" && entry.DeviceID == "" {
			return policy, nil, errors.New("invalid signing key grant")
		}
		secret, err := ReadSecret(entry.File)
		if err != nil {
			return policy, nil, err
		}
		keys[entry.ID] = Key{entry.ID, secret, entry.Grant, entry.DeviceID}
	}
	return policy, keys, nil
}

// GenerateSecretFile writes a new private random key exclusively, without
// returning or printing the encoded secret. Existing keys are never overwritten.
func GenerateSecretFile(path string) error {
	secret := make([]byte, 64)
	if _, err := rand.Read(secret); err != nil {
		return errors.New("generating signing key failed")
	}
	encoded := base64.StdEncoding.EncodeToString(secret)
	stored, err := secretref.EnsureFile(path, func() (string, error) { return encoded, nil })
	if err != nil {
		return fmt.Errorf("creating signing key file failed: %w", err)
	}
	// EnsureFile returns an existing key as success; only a new one matches.
	if stored.Value != encoded {
		return errors.New("signing key file already exists")
	}
	return nil
}
