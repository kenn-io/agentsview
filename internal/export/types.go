// Package export defines shared JSON DTOs for exported report
// metadata. Keep these types additive and versioned because multiple CLI and
// API surfaces depend on their field names.
package export

import (
	"time"

	"go.kenn.io/agentsview/internal/money"
)

const (
	UsageDailySchemaVersion            = 6
	ActivityReportSchemaVersion        = 9
	SessionSummarySchemaVersion        = 7
	SessionSummaryIDOrderSchemaVersion = 8
)

// CostSource is a closed contract enum. Adding a value requires a schema version
// bump for any export surface that emits it.
type CostSource string

const (
	CostSourceComputed CostSource = "computed"
	CostSourceReported CostSource = "reported"
	CostSourceMixed    CostSource = "mixed"
)

type PricingBlock struct {
	Source              string                            `json:"source"`
	TableVersion        string                            `json:"table_version"`
	LatestRowUpdatedAt  *time.Time                        `json:"latest_row_updated_at"`
	CustomOverrideCount int                               `json:"custom_override_count"`
	EffectiveRowCount   int                               `json:"effective_row_count"`
	Digest              string                            `json:"digest"`
	CostSource          CostSource                        `json:"cost_source"`
	Fallback            PricingFallback                   `json:"fallback"`
	Models              map[string]ModelPricingProvenance `json:"models"`
}

type PricingFallback struct {
	Used   bool     `json:"used"`
	Models []string `json:"models"`
}

type ModelPricingProvenance struct {
	CostSource  CostSource           `json:"cost_source"`
	Resolutions []EffectiveModelRate `json:"resolutions"`
}

type EffectiveModelRate struct {
	PricedModel           string      `json:"priced_model"`
	MatchedPattern        *string     `json:"matched_pattern"`
	InputCostPerMTok      money.Money `json:"input_cost_per_mtok"`
	OutputCostPerMTok     money.Money `json:"output_cost_per_mtok"`
	CacheWriteCostPerMTok money.Money `json:"cache_write_cost_per_mtok"`
	// Zero means no separate 1h cache-write rate; 1h writes bill at
	// cache_write_cost_per_mtok.
	CacheWrite1hCostPerMTok money.Money        `json:"cache_write_1h_cost_per_mtok"`
	CacheReadCostPerMTok    money.Money        `json:"cache_read_cost_per_mtok"`
	CostSource              CostSource         `json:"cost_source"`
	Bands                   []PricingBand      `json:"bands"`
	Application             PricingApplication `json:"application"`
}

type PricingBand struct {
	AboveInputTokens    int         `json:"above_input_tokens"`
	InputPerMTok        money.Money `json:"input_cost_per_mtok"`
	OutputPerMTok       money.Money `json:"output_cost_per_mtok"`
	CacheWritePerMTok   money.Money `json:"cache_write_cost_per_mtok"`
	CacheWrite1hPerMTok money.Money `json:"cache_write_1h_cost_per_mtok"`
	CacheReadPerMTok    money.Money `json:"cache_read_cost_per_mtok"`
	UpdatedAt           *time.Time  `json:"-"`
}

type PricingApplication struct {
	BaseRequestCount  int                  `json:"base_request_count"`
	AggregateRowCount int                  `json:"aggregate_row_count"`
	Bands             []AppliedPricingBand `json:"bands"`
}

type AppliedPricingBand struct {
	AboveInputTokens int `json:"above_input_tokens"`
	RequestCount     int `json:"request_count"`
}

// ProjectResolution is a closed contract enum. Adding a value requires a schema
// version bump for any export surface that emits it.
type ProjectResolution string

const (
	ProjectResolutionResolved  ProjectResolution = "resolved"
	ProjectResolutionUnknown   ProjectResolution = "unknown"
	ProjectResolutionAmbiguous ProjectResolution = "ambiguous"
)

type ProjectKind string

const (
	ProjectKindGitRemote   ProjectKind = "git_remote"
	ProjectKindMachineRoot ProjectKind = "machine_root"
)

type WorktreeRelationship string

const (
	WorktreeMain    WorktreeRelationship = "main_worktree"
	WorktreeLinked  WorktreeRelationship = "linked_worktree"
	WorktreeNone    WorktreeRelationship = "not_a_worktree"
	WorktreeUnknown WorktreeRelationship = "unknown"
)

type CheckoutState string

const (
	CheckoutBranch   CheckoutState = "branch"
	CheckoutDetached CheckoutState = "detached"
	CheckoutUnknown  CheckoutState = "unknown"
)

type IdentityScope struct {
	ArchiveID   string
	ArchiveSalt string
	MachineID   string
}

type ProjectIdentity struct {
	Key              string      `json:"key"`
	Kind             ProjectKind `json:"kind"`
	NormalizedRemote string      `json:"normalized_remote,omitempty"`
	RootKey          string      `json:"root_key,omitempty"`
	RepositoryKey    string      `json:"repository_key"`
}

// StoredProjectIdentity is an internal derivation used by archive migration
// and UI-oriented legacy queries. It must never be serialized as evidence.
type StoredProjectIdentity struct {
	Key              string `json:"-"`
	KeySource        string `json:"-"`
	NormalizedRemote string `json:"-"`
	RootPath         string `json:"-"`
	MachineLocal     bool   `json:"-"`
}

type WorktreeReference struct {
	Relationship  WorktreeRelationship `json:"relationship"`
	WorktreeKey   string               `json:"worktree_key,omitempty"`
	RepositoryKey string               `json:"repository_key,omitempty"`
}

type CheckoutReference struct {
	State  CheckoutState `json:"state"`
	Branch string        `json:"branch,omitempty"`
}

type ProjectReference struct {
	ProjectKey            string            `json:"project_key"`
	DisplayLabel          string            `json:"display_label"`
	Resolution            ProjectResolution `json:"resolution"`
	Identity              *ProjectIdentity  `json:"identity,omitempty"`
	Worktree              WorktreeReference `json:"worktree"`
	Checkout              CheckoutReference `json:"checkout"`
	LocalAncestorRootKeys []string          `json:"local_ancestor_root_keys,omitempty"`
	ReadOnly              bool              `json:"read_only,omitzero"`
}

type RemoteSelection struct {
	Resolution ProjectResolution
	Name       string
	Raw        string
	Normalized string
}

type ProjectMapEntry struct {
	DisplayLabel string            `json:"display_label"`
	ProjectKey   string            `json:"-"`
	Resolution   ProjectResolution `json:"resolution"`
	Identity     *ProjectIdentity  `json:"identity,omitempty"`
}

type ProjectIdentityInput struct {
	DisplayLabel     string
	RootPath         string
	GitRemote        string
	GitRemoteName    string
	RemoteSelection  RemoteSelection
	RepositoryPath   string
	WorktreeName     string
	WorktreeRootPath string
	WorktreeKind     WorktreeRelationship
	GitBranch        string
	Detached         bool
}

type ProjectIdentityObservation struct {
	SessionID            string               `json:"session_id"`
	SourceArchiveID      string               `json:"-"`
	SourceArchiveSalt    string               `json:"-"`
	Project              string               `json:"project"`
	Machine              string               `json:"machine"`
	RootPath             string               `json:"root_path"`
	GitRemote            string               `json:"git_remote"`
	GitRemoteName        string               `json:"git_remote_name"`
	RepositoryPath       string               `json:"repository_path"`
	WorktreeName         string               `json:"worktree_name"`
	WorktreeRootPath     string               `json:"worktree_root_path"`
	WorktreeRelationship WorktreeRelationship `json:"worktree_relationship"`
	CheckoutState        CheckoutState        `json:"checkout_state"`
	GitBranch            string               `json:"git_branch"`
	RemoteResolution     ProjectResolution    `json:"remote_resolution"`
	RemoteCandidateCount int                  `json:"remote_candidate_count"`
	ObservedAt           time.Time            `json:"observed_at"`
	NormalizedRemote     string               `json:"normalized_remote"`
	KeySource            string               `json:"key_source"`
	Key                  string               `json:"key"`
	// SourceRecorded marks a repository URL the session source recorded,
	// which may repair a stored snapshot that lacks one. It is not stored.
	SourceRecorded bool `json:"-"`
	// OriginImported marks an authoritative per-session identity loaded from
	// origin metadata, exempting it from local checkout freshness checks.
	OriginImported bool `json:"-"`
	// RemoteInherited reports that GitRemote was inherited from another
	// checkout of the same project rather than observed directly on this path.
	RemoteInherited bool `json:"-"`
	// CheckoutMissing reports that permitted local discovery confirmed the
	// session's working directory no longer exists on disk (ENOENT).
	CheckoutMissing bool `json:"-"`
	// CheckoutPresent reports that permitted local discovery confirmed the
	// session's working directory exists on disk without a Git repository.
	CheckoutPresent bool `json:"-"`
	// CheckoutBoundaryPath holds the verified checkout root directory when
	// CheckoutPresent was observed within a known or mapped worktree boundary.
	// Stored locally on SQLite snapshots for rebuild restoration, never exported.
	CheckoutBoundaryPath string `json:"-"`
}

type SessionExportCursor struct {
	Next string `json:"next"`
}

type SessionExportError struct {
	Error      string `json:"error"`
	Message    string `json:"message"`
	DatabaseID string `json:"database_id,omitempty"`
}

// SessionClassification is a closed contract enum. Adding a value requires a schema
// version bump for any export surface that emits it.
type SessionClassification string

const (
	SessionClassificationInteractive SessionClassification = "interactive"
	SessionClassificationAutomated   SessionClassification = "automated"
)
