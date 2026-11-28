// Package rawsync defines the authenticated raw-ingest custody domain.
package rawsync

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawpath"
)

var (
	ErrInvalid       = errors.New("invalid raw sync value")
	ErrNotFound      = errors.New("raw sync object not found")
	ErrConflict      = errors.New("raw sync conflict")
	ErrMissingObject = errors.New("raw sync manifest references missing object")
)

const (
	ManifestSchemaVersion        = 1
	aliasesManifestSchemaVersion = 2
	maxRootAliases               = 32
	maxOpaqueIDBytes             = 128
	maxSourceKeyBytes            = 4096
)

// ManifestVersionForAliases selects the oldest wire format that carries the aliases.
func ManifestVersionForAliases(aliases []string) int {
	if len(aliases) == 0 {
		return ManifestSchemaVersion
	}
	return aliasesManifestSchemaVersion
}

// AuthIdentity is the tenant and device identity supplied by authentication.
type AuthIdentity struct {
	TenantID string
	DeviceID string
}

// NewAuthIdentity validates authenticated tenant and device identifiers.
func NewAuthIdentity(tenantID, deviceID string) (AuthIdentity, error) {
	if err := validateOpaqueID("tenant", tenantID); err != nil {
		return AuthIdentity{}, err
	}
	if err := validateOpaqueID("device", deviceID); err != nil {
		return AuthIdentity{}, err
	}
	return AuthIdentity{TenantID: tenantID, DeviceID: deviceID}, nil
}

// ObjectRef is the semantic identity of one immutable source object.
type ObjectRef struct {
	SHA256 string `json:"sha256"`
	Length int64  `json:"length"`
}

// NewObjectRef validates and constructs an immutable object reference.
func NewObjectRef(sha256 string, length int64) (ObjectRef, error) {
	if !isCanonicalSHA256(sha256) {
		return ObjectRef{}, fmt.Errorf("%w: object digest must be lowercase SHA-256", ErrInvalid)
	}
	if length < 0 {
		return ObjectRef{}, fmt.Errorf("%w: object length must not be negative", ErrInvalid)
	}
	return ObjectRef{SHA256: sha256, Length: length}, nil
}

// ManifestKind identifies whether a manifest captures source files or removal.
type ManifestKind string

const (
	ManifestSnapshot  ManifestKind = "snapshot"
	ManifestTombstone ManifestKind = "tombstone"
)

// Entry describes one logical source file and its ordered object slices.
// ModTimeNS is the captured source modification time in Unix nanoseconds;
// zero means the generation predates mod-time capture.
type Entry struct {
	Path      string      `json:"path"`
	Type      string      `json:"type"`
	Length    int64       `json:"length"`
	ModTimeNS int64       `json:"mod_time_ns,omitzero"`
	Objects   []ObjectRef `json:"objects"`
}

// Manifest declares one complete logical provider-source generation.
type Manifest struct {
	SchemaVersion         int              `json:"schema_version"`
	Provider              parser.AgentType `json:"provider"`
	ConfiguredRootID      string           `json:"configured_root_id"`
	SourceKey             string           `json:"source_key"`
	ExpectedParentReceipt string           `json:"expected_parent_receipt,omitempty"`
	CaptureID             string           `json:"capture_id"`
	CapturedAt            time.Time        `json:"captured_at"`
	Kind                  ManifestKind     `json:"kind"`
	Entries               []Entry          `json:"entries,omitempty"`
	RootAliases           []string         `json:"root_aliases,omitempty"`
}

// ManifestLimits bounds work and retained metadata before object-store access.
type ManifestLimits struct {
	MaxCanonicalBytes int
	MaxEntries        int
	MaxObjects        int
	MaxPathBytes      int
	MaxFileBytes      int64
}

// DefaultManifestLimits returns the production manifest validation bounds.
func DefaultManifestLimits() ManifestLimits {
	return ManifestLimits{
		MaxCanonicalBytes: 1 << 20,
		MaxEntries:        4096,
		MaxObjects:        16384,
		MaxPathBytes:      4096,
		MaxFileBytes:      16 << 30,
	}
}

// CanonicalManifest is an authenticated, validated manifest ready for custody.
type CanonicalManifest struct {
	Identity      AuthIdentity
	Manifest      Manifest
	ManifestID    string
	CanonicalJSON []byte
	Objects       []ObjectRef
}

type canonicalEnvelope struct {
	SchemaVersion         int              `json:"schema_version"`
	TenantID              string           `json:"tenant_id"`
	DeviceID              string           `json:"device_id"`
	Provider              parser.AgentType `json:"provider"`
	ConfiguredRootID      string           `json:"configured_root_id"`
	SourceKey             string           `json:"source_key"`
	ExpectedParentReceipt string           `json:"expected_parent_receipt,omitempty"`
	CaptureID             string           `json:"capture_id"`
	CapturedAt            time.Time        `json:"captured_at"`
	Kind                  ManifestKind     `json:"kind"`
	Entries               []Entry          `json:"entries,omitempty"`
	RootAliases           []string         `json:"root_aliases,omitempty"`
}

// ParseCanonicalManifest reconstructs a canonical manifest only when the
// stored envelope exactly matches its authenticated identity and digest.
func ParseCanonicalManifest(
	identity AuthIdentity,
	manifestID string,
	canonicalJSON []byte,
	limits ManifestLimits,
) (CanonicalManifest, error) {
	if err := validateManifestLimits(limits); err != nil {
		return CanonicalManifest{}, err
	}
	if !isCanonicalSHA256(manifestID) {
		return CanonicalManifest{}, fmt.Errorf("%w: manifest digest must be lowercase SHA-256", ErrInvalid)
	}
	if len(canonicalJSON) == 0 || len(canonicalJSON) > limits.MaxCanonicalBytes {
		return CanonicalManifest{}, fmt.Errorf("%w: canonical manifest size is invalid", ErrInvalid)
	}
	var envelope canonicalEnvelope
	if err := json.Unmarshal(canonicalJSON, &envelope); err != nil {
		return CanonicalManifest{}, fmt.Errorf("%w: decoding canonical raw manifest: %w", ErrInvalid, err)
	}
	if envelope.TenantID != identity.TenantID || envelope.DeviceID != identity.DeviceID {
		return CanonicalManifest{}, fmt.Errorf("%w: canonical manifest identity does not match authentication", ErrInvalid)
	}
	validated, err := ValidateAndCanonicalize(identity, Manifest{
		SchemaVersion:         envelope.SchemaVersion,
		Provider:              envelope.Provider,
		ConfiguredRootID:      envelope.ConfiguredRootID,
		SourceKey:             envelope.SourceKey,
		ExpectedParentReceipt: envelope.ExpectedParentReceipt,
		CaptureID:             envelope.CaptureID,
		CapturedAt:            envelope.CapturedAt,
		Kind:                  envelope.Kind,
		Entries:               envelope.Entries,
		RootAliases:           envelope.RootAliases,
	}, limits)
	if err != nil {
		return CanonicalManifest{}, err
	}
	if validated.ManifestID != manifestID || !bytes.Equal(validated.CanonicalJSON, canonicalJSON) {
		return CanonicalManifest{}, fmt.Errorf("%w: canonical manifest envelope is inconsistent", ErrInvalid)
	}
	return validated, nil
}

// ValidateAndCanonicalize binds authentication to validated canonical bytes.
func ValidateAndCanonicalize(
	identity AuthIdentity,
	manifest Manifest,
	limits ManifestLimits,
) (CanonicalManifest, error) {
	canonicalIdentity, err := NewAuthIdentity(identity.TenantID, identity.DeviceID)
	if err != nil || canonicalIdentity != identity {
		return CanonicalManifest{}, fmt.Errorf("%w: authenticated identity is not canonical", ErrInvalid)
	}
	if err := validateManifestLimits(limits); err != nil {
		return CanonicalManifest{}, err
	}
	if err := validateManifestHeader(manifest); err != nil {
		return CanonicalManifest{}, err
	}
	if err := validateManifestCardinality(manifest, limits); err != nil {
		return CanonicalManifest{}, err
	}

	canonical := manifest
	canonical.CapturedAt = manifest.CapturedAt.UTC()
	canonical.Entries = cloneEntries(manifest.Entries)
	canonical.RootAliases, err = normalizeRootAliases(manifest.RootAliases)
	if err != nil {
		return CanonicalManifest{}, err
	}
	slices.SortFunc(canonical.Entries, func(a, b Entry) int {
		return strings.Compare(a.Path, b.Path)
	})
	objects, err := validateEntries(canonical, limits)
	if err != nil {
		return CanonicalManifest{}, err
	}

	envelope := canonicalEnvelope{
		SchemaVersion:         canonical.SchemaVersion,
		TenantID:              identity.TenantID,
		DeviceID:              identity.DeviceID,
		Provider:              canonical.Provider,
		ConfiguredRootID:      canonical.ConfiguredRootID,
		SourceKey:             canonical.SourceKey,
		ExpectedParentReceipt: canonical.ExpectedParentReceipt,
		CaptureID:             canonical.CaptureID,
		CapturedAt:            canonical.CapturedAt,
		Kind:                  canonical.Kind,
		Entries:               canonical.Entries,
		RootAliases:           canonical.RootAliases,
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return CanonicalManifest{}, fmt.Errorf("encoding canonical raw manifest: %w", err)
	}
	encoded = append(encoded, '\n')
	if len(encoded) > limits.MaxCanonicalBytes {
		return CanonicalManifest{}, fmt.Errorf(
			"%w: canonical manifest exceeds %d bytes", ErrInvalid, limits.MaxCanonicalBytes,
		)
	}
	digest := sha256.Sum256(encoded)
	return CanonicalManifest{
		Identity:      identity,
		Manifest:      canonical,
		ManifestID:    hex.EncodeToString(digest[:]),
		CanonicalJSON: encoded,
		Objects:       objects,
	}, nil
}

// ValidateManifestForUpload applies server upload policy before local capture
// commits bytes. It reserves the largest valid authentication envelope and a
// future parent receipt so a queued manifest cannot become oversized later.
func ValidateManifestForUpload(manifest Manifest, limits ManifestLimits) error {
	prospective := manifest
	if prospective.ExpectedParentReceipt == "" {
		prospective.ExpectedParentReceipt = strings.Repeat("0", 64)
	}
	identity, err := NewAuthIdentity(
		strings.Repeat(`"`, maxOpaqueIDBytes),
		strings.Repeat(`"`, maxOpaqueIDBytes),
	)
	if err != nil {
		return err
	}
	_, err = ValidateAndCanonicalize(identity, prospective, limits)
	return err
}

// ValidateCanonicalManifest verifies canonical integrity without imposing a
// deployment's policy limits a second time.
func ValidateCanonicalManifest(manifest CanonicalManifest) error {
	limits := integrityManifestLimits(manifest)
	validated, err := ValidateAndCanonicalize(manifest.Identity, manifest.Manifest, limits)
	if err != nil || validated.ManifestID != manifest.ManifestID ||
		!bytes.Equal(validated.CanonicalJSON, manifest.CanonicalJSON) ||
		!slices.Equal(validated.Objects, manifest.Objects) ||
		!manifestsEqual(validated.Manifest, manifest.Manifest) {
		return fmt.Errorf("%w: canonical raw manifest is inconsistent", ErrInvalid)
	}
	return nil
}

// manifestsEqual reports whether two manifests are identical, including entry
// order and the captured-at location, so a noncanonical struct cannot ride
// along with canonical bytes.
func manifestsEqual(a, b Manifest) bool {
	return a.SchemaVersion == b.SchemaVersion &&
		a.Provider == b.Provider &&
		a.ConfiguredRootID == b.ConfiguredRootID &&
		a.SourceKey == b.SourceKey &&
		a.ExpectedParentReceipt == b.ExpectedParentReceipt &&
		a.CaptureID == b.CaptureID &&
		a.CapturedAt.Equal(b.CapturedAt) &&
		a.CapturedAt.Location() == b.CapturedAt.Location() &&
		a.Kind == b.Kind &&
		slices.Equal(a.RootAliases, b.RootAliases) &&
		slices.EqualFunc(a.Entries, b.Entries, entriesEqual)
}

func entriesEqual(a, b Entry) bool {
	return a.Path == b.Path && a.Type == b.Type && a.Length == b.Length &&
		a.ModTimeNS == b.ModTimeNS && slices.Equal(a.Objects, b.Objects)
}

func validateManifestLimits(limits ManifestLimits) error {
	if limits.MaxCanonicalBytes <= 0 || limits.MaxEntries <= 0 ||
		limits.MaxObjects <= 0 || limits.MaxPathBytes <= 0 || limits.MaxFileBytes <= 0 {
		return fmt.Errorf("%w: manifest limits must be positive", ErrInvalid)
	}
	return nil
}

func validateManifestCardinality(manifest Manifest, limits ManifestLimits) error {
	if len(manifest.RootAliases) > maxRootAliases {
		return fmt.Errorf("%w: manifest root alias limit exceeded", ErrInvalid)
	}
	if len(manifest.Entries) > limits.MaxEntries {
		return fmt.Errorf("%w: manifest entry limit exceeded", ErrInvalid)
	}
	objectCount := 0
	for _, entry := range manifest.Entries {
		if len(entry.Objects) > limits.MaxObjects-objectCount {
			return fmt.Errorf("%w: manifest object limit exceeded", ErrInvalid)
		}
		objectCount += len(entry.Objects)
	}
	return nil
}

func integrityManifestLimits(manifest CanonicalManifest) ManifestLimits {
	limits := ManifestLimits{
		MaxCanonicalBytes: max(1, len(manifest.CanonicalJSON)),
		MaxEntries:        max(1, len(manifest.Manifest.Entries)),
		MaxObjects:        1,
		MaxPathBytes:      1,
		MaxFileBytes:      1,
	}
	for _, entry := range manifest.Manifest.Entries {
		limits.MaxObjects += len(entry.Objects)
		limits.MaxPathBytes = max(limits.MaxPathBytes, len(entry.Path))
		limits.MaxFileBytes = max(limits.MaxFileBytes, entry.Length)
	}
	return limits
}

func validateManifestHeader(manifest Manifest) error {
	if manifest.SchemaVersion != ManifestSchemaVersion &&
		manifest.SchemaVersion != aliasesManifestSchemaVersion {
		return fmt.Errorf("%w: unsupported manifest schema version %d", ErrInvalid, manifest.SchemaVersion)
	}
	if manifest.SchemaVersion == ManifestSchemaVersion && len(manifest.RootAliases) != 0 {
		return fmt.Errorf("%w: manifest schema version 1 cannot declare root aliases", ErrInvalid)
	}
	if err := validateProvider(manifest.Provider); err != nil {
		return err
	}
	if err := validateOpaqueID("configured root", manifest.ConfiguredRootID); err != nil {
		return err
	}
	if err := validateSourceKey(manifest.SourceKey); err != nil {
		return err
	}
	if manifest.ExpectedParentReceipt != "" && !isCanonicalSHA256(manifest.ExpectedParentReceipt) {
		return fmt.Errorf("%w: expected parent receipt must be lowercase hexadecimal", ErrInvalid)
	}
	if err := validateOpaqueID("capture", manifest.CaptureID); err != nil {
		return err
	}
	if manifest.CapturedAt.IsZero() {
		return fmt.Errorf("%w: capture time is required", ErrInvalid)
	}
	switch manifest.Kind {
	case ManifestSnapshot:
		if len(manifest.Entries) == 0 {
			return fmt.Errorf("%w: snapshot manifest requires entries", ErrInvalid)
		}
	case ManifestTombstone:
		if len(manifest.Entries) != 0 {
			return fmt.Errorf("%w: tombstone manifest cannot contain entries", ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: unsupported manifest kind %q", ErrInvalid, manifest.Kind)
	}
	return nil
}

// NormalizeRootAliases validates and sorts absolute client-side root aliases.
// The aliases are lookup prefixes only; hosted replay never probes them.
func NormalizeRootAliases(aliases []string) ([]string, error) {
	return normalizeRootAliases(aliases)
}

func normalizeRootAliases(aliases []string) ([]string, error) {
	if len(aliases) > maxRootAliases {
		return nil, fmt.Errorf("%w: manifest root alias limit exceeded", ErrInvalid)
	}
	validated := slices.Clone(aliases)
	seen := make(map[string]struct{}, len(validated))
	for _, alias := range validated {
		if err := validateSourceKey(alias); err != nil {
			return nil, fmt.Errorf("%w: invalid manifest root alias", ErrInvalid)
		}
		normalized := strings.ReplaceAll(alias, `\`, "/")
		absolute := strings.HasPrefix(normalized, "/") ||
			len(normalized) >= 3 && ((normalized[0] >= 'A' && normalized[0] <= 'Z') ||
				(normalized[0] >= 'a' && normalized[0] <= 'z')) && normalized[1] == ':' && normalized[2] == '/'
		if !absolute {
			return nil, fmt.Errorf("%w: manifest root alias must be absolute", ErrInvalid)
		}
		for part := range strings.SplitSeq(normalized, "/") {
			if part == "." || part == ".." {
				return nil, fmt.Errorf("%w: manifest root alias is not normalized", ErrInvalid)
			}
		}
		if _, exists := seen[alias]; exists {
			return nil, fmt.Errorf("%w: duplicate manifest root alias", ErrInvalid)
		}
		seen[alias] = struct{}{}
	}
	slices.Sort(validated)
	return validated, nil
}

func validateSourceKey(value string) error {
	if value == "" || len(value) > maxSourceKeyBytes || !utf8.ValidString(value) {
		return fmt.Errorf("%w: source key is missing, oversized, or invalid UTF-8", ErrInvalid)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: source key contains a control character", ErrInvalid)
		}
	}
	return nil
}

func validateEntries(manifest Manifest, limits ManifestLimits) ([]ObjectRef, error) {
	if len(manifest.Entries) > limits.MaxEntries {
		return nil, fmt.Errorf("%w: manifest entry limit exceeded", ErrInvalid)
	}
	byDigest := make(map[string]ObjectRef)
	filePaths := make(map[string]string, len(manifest.Entries))
	directoryPaths := make(map[string]string)
	objectCount := 0
	for _, entry := range manifest.Entries {
		if err := validateEntryPath(entry.Path, limits.MaxPathBytes); err != nil {
			return nil, err
		}
		if err := claimEntryPath(entry.Path, filePaths, directoryPaths); err != nil {
			return nil, err
		}
		if entry.Type != "file" {
			return nil, fmt.Errorf("%w: unsupported entry type %q", ErrInvalid, entry.Type)
		}
		if entry.Length < 0 || entry.Length > limits.MaxFileBytes {
			return nil, fmt.Errorf("%w: entry length is outside configured limits", ErrInvalid)
		}
		if len(entry.Objects) == 0 {
			return nil, fmt.Errorf("%w: file entry requires at least one object", ErrInvalid)
		}
		objectCount += len(entry.Objects)
		if objectCount > limits.MaxObjects {
			return nil, fmt.Errorf("%w: manifest object limit exceeded", ErrInvalid)
		}
		var total int64
		for _, object := range entry.Objects {
			validated, objectErr := NewObjectRef(object.SHA256, object.Length)
			if objectErr != nil || validated != object {
				return nil, fmt.Errorf("%w: invalid object reference", ErrInvalid)
			}
			if object.Length > entry.Length-total {
				return nil, fmt.Errorf("%w: object lengths exceed entry length", ErrInvalid)
			}
			total += object.Length
			if previous, ok := byDigest[object.SHA256]; ok && previous.Length != object.Length {
				return nil, fmt.Errorf("%w: digest has conflicting lengths", ErrInvalid)
			}
			byDigest[object.SHA256] = object
		}
		if total != entry.Length {
			return nil, fmt.Errorf("%w: object lengths do not equal entry length", ErrInvalid)
		}
	}
	objects := make([]ObjectRef, 0, len(byDigest))
	for _, object := range byDigest {
		objects = append(objects, object)
	}
	slices.SortFunc(objects, func(a, b ObjectRef) int {
		if byHash := strings.Compare(a.SHA256, b.SHA256); byHash != 0 {
			return byHash
		}
		return cmp.Compare(a.Length, b.Length)
	})
	return objects, nil
}

func validateEntryPath(value string, maxBytes int) error {
	if err := rawpath.Validate(value, maxBytes); err != nil {
		return fmt.Errorf("%w: entry path: %w", ErrInvalid, err)
	}
	return nil
}

// claimEntryPath records one file entry path and rejects the collisions that
// make a manifest unmaterializable: two entries claiming one logical
// location, exactly or under case-insensitive platform comparison, and one
// file path doubling as a parent directory of another. Detection works from
// maps of already-claimed locations, so the outcome never depends on entry
// order.
func claimEntryPath(entryPath string, filePaths, directoryPaths map[string]string) error {
	key := rawpath.PlatformKey(entryPath)
	if other, ok := filePaths[key]; ok {
		if other == entryPath {
			return fmt.Errorf("%w: duplicate manifest path %q", ErrInvalid, entryPath)
		}
		return fmt.Errorf(
			"%w: manifest path %q differs from %q only by letter case", ErrInvalid, entryPath, other,
		)
	}
	if descendant, ok := directoryPaths[key]; ok {
		return fmt.Errorf(
			"%w: manifest file path %q is also a parent directory of %q",
			ErrInvalid, entryPath, descendant,
		)
	}
	filePaths[key] = entryPath
	for ancestor := key; ; {
		slash := strings.LastIndex(ancestor, "/")
		if slash <= 0 {
			return nil
		}
		ancestor = ancestor[:slash]
		if file, ok := filePaths[ancestor]; ok {
			return fmt.Errorf(
				"%w: manifest file path %q is also a parent directory of %q", ErrInvalid, file, entryPath,
			)
		}
		if _, ok := directoryPaths[ancestor]; !ok {
			directoryPaths[ancestor] = entryPath
		}
	}
}

// validateProvider fails closed for providers the server cannot classify and
// for providers whose raw source trees must never leave the device.
func validateProvider(provider parser.AgentType) error {
	if err := validateOpaqueID("provider", string(provider)); err != nil {
		return err
	}
	def, ok := parser.AgentByType(provider)
	if !ok {
		return fmt.Errorf("%w: unknown provider %q", ErrInvalid, provider)
	}
	if def.RemoteSyncExcluded {
		return fmt.Errorf("%w: provider %q is excluded from remote sync", ErrInvalid, provider)
	}
	return nil
}

func cloneEntries(source []Entry) []Entry {
	if len(source) == 0 {
		return nil
	}
	cloned := make([]Entry, len(source))
	for i, entry := range source {
		cloned[i] = entry
		cloned[i].Objects = append([]ObjectRef(nil), entry.Objects...)
	}
	return cloned
}

func validateOpaqueID(name, value string) error {
	if value == "" {
		return fmt.Errorf("%w: %s identifier is required", ErrInvalid, name)
	}
	if len(value) > maxOpaqueIDBytes {
		return fmt.Errorf("%w: %s identifier exceeds %d bytes", ErrInvalid, name, maxOpaqueIDBytes)
	}
	if !utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return fmt.Errorf("%w: %s identifier is not canonical UTF-8", ErrInvalid, name)
	}
	if strings.ContainsAny(value, `/\`) {
		return fmt.Errorf("%w: %s identifier contains a path separator", ErrInvalid, name)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: %s identifier contains a control character", ErrInvalid, name)
		}
	}
	return nil
}

func isCanonicalSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}
