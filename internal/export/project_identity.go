package export

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
)

const (
	ProjectIdentityKeySourceGitRemote = "git_remote"
	ProjectIdentityKeySourceRootPath  = "root_path"
)

// NormalizeGitRemote converts discoverable network remotes to a stable
// host/path label. Local filesystem remotes are intentionally ignored because
// they are machine-specific and cannot identify a project across archives.
func NormalizeGitRemote(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "/") {
		return "", false
	}
	if strings.HasPrefix(strings.ToLower(raw), "file://") {
		return "", false
	}
	if looksWindowsDrivePath(raw) {
		return "", false
	}

	var host, repoPath string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", false
		}
		scheme := strings.ToLower(u.Scheme)
		switch scheme {
		case "ssh", "git", "https", "http":
		default:
			return "", false
		}
		host = normalizeGitRemoteHost(u.Hostname(), scheme, u.Port())
		repoPath = u.EscapedPath()
		if p, err := url.PathUnescape(repoPath); err == nil {
			repoPath = p
		}
	} else {
		var ok bool
		host, repoPath, ok = splitSCPGitRemote(raw)
		if !ok {
			return "", false
		}
		if suffix := strings.IndexAny(repoPath, "?#"); suffix >= 0 {
			repoPath = repoPath[:suffix]
		}
		host = normalizeGitRemoteHost(host, "", "")
	}

	repoPath = strings.TrimSpace(repoPath)
	if host == "" || repoPath == "" {
		return "", false
	}
	cleaned := path.Clean("/" + strings.ReplaceAll(repoPath, "\\", "/"))
	cleaned = strings.Trim(cleaned, "/")
	cleaned = strings.TrimSuffix(cleaned, ".git")
	cleaned = strings.Trim(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return "", false
	}
	return host + "/" + cleaned, true
}

func normalizeGitRemoteHost(host, scheme, port string) string {
	host = strings.TrimSuffix(
		strings.ToLower(strings.TrimSpace(host)), ".")
	if parsed := net.ParseIP(host); parsed != nil {
		host = parsed.String()
		if parsed.To4() != nil {
			if port != "" && !defaultGitRemotePort(scheme, port) {
				return net.JoinHostPort(host, port)
			}
			return host
		}
		if port == "" || defaultGitRemotePort(scheme, port) {
			return "[" + host + "]"
		}
		return net.JoinHostPort(host, port)
	}
	if port != "" && !defaultGitRemotePort(scheme, port) {
		return net.JoinHostPort(host, port)
	}
	return host
}

func defaultGitRemotePort(scheme, port string) bool {
	switch scheme {
	case "ssh":
		return port == "22"
	case "git":
		return port == "9418"
	case "https":
		return port == "443"
	case "http":
		return port == "80"
	default:
		return false
	}
}

func SanitizeGitRemoteForStorage(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	wantNorm, ok := NormalizeGitRemote(raw)
	if !ok {
		return ""
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		u.User = nil
		u.RawQuery = ""
		u.ForceQuery = false
		u.Fragment = ""
		sanitized := u.String()
		if gotNorm, ok := NormalizeGitRemote(sanitized); !ok || gotNorm != wantNorm {
			return ""
		}
		return sanitized
	}
	host, repoPath, ok := splitSCPGitRemote(raw)
	if !ok {
		return ""
	}
	if suffix := strings.IndexAny(repoPath, "?#"); suffix >= 0 {
		repoPath = repoPath[:suffix]
	}
	sanitized := host + ":" + repoPath
	if gotNorm, ok := NormalizeGitRemote(sanitized); ok && gotNorm == wantNorm {
		return sanitized
	}
	u := &url.URL{
		Scheme: "ssh",
		Host:   host,
		Path:   "/" + strings.TrimLeft(strings.ReplaceAll(repoPath, "\\", "/"), "/"),
	}
	sanitized = u.String()
	if gotNorm, ok := NormalizeGitRemote(sanitized); !ok || gotNorm != wantNorm {
		return ""
	}
	return sanitized
}

// WithRecordedGitRemote applies a repository URL that the session source
// recorded at session time. The source names no git config remote.
func WithRecordedGitRemote(
	obs ProjectIdentityObservation, remote string,
) ProjectIdentityObservation {
	remote = SanitizeGitRemoteForStorage(remote)
	if remote == "" {
		return obs
	}
	obs.GitRemote = remote
	obs.GitRemoteName = ""
	obs.RemoteResolution = ProjectResolutionResolved
	obs.RemoteCandidateCount = 1
	obs.SourceRecorded = true
	return obs
}

func SanitizeStoredProjectIdentityObservation(
	obs ProjectIdentityObservation,
) ProjectIdentityObservation {
	if obs.RemoteResolution == ProjectResolutionAmbiguous {
		obs.GitRemote = ""
		obs.GitRemoteName = ""
		obs.NormalizedRemote = ""
		obs.KeySource = ""
		obs.Key = ""
		return obs
	}
	obs.GitRemote = SanitizeGitRemoteForStorage(obs.GitRemote)
	identity := BuildStoredProjectIdentity(ProjectIdentityInput{
		RootPath:         obs.RootPath,
		GitRemote:        obs.GitRemote,
		GitRemoteName:    obs.GitRemoteName,
		WorktreeName:     obs.WorktreeName,
		WorktreeRootPath: obs.WorktreeRootPath,
	})
	obs.NormalizedRemote = identity.NormalizedRemote
	obs.KeySource = identity.KeySource
	obs.Key = identity.Key
	return obs
}

func SelectRemote(remotes map[string]string) (name string, raw string, ok bool) {
	selection := ResolveRemoteSelection(remotes)
	if selection.Resolution == ProjectResolutionResolved {
		return selection.Name, selection.Raw, true
	}
	return "", "", false
}

func ResolveRemoteSelection(remotes map[string]string) RemoteSelection {
	if raw, exists := remotes["origin"]; exists {
		if normalized, ok := NormalizeGitRemote(raw); ok {
			return RemoteSelection{
				Resolution: ProjectResolutionResolved,
				Name:       "origin",
				Raw:        raw,
				Normalized: normalized,
			}
		}
	}

	names := make([]string, 0, len(remotes))
	for name := range remotes {
		names = append(names, name)
	}
	sort.Strings(names)

	byRemote := make(map[string]RemoteSelection)
	for _, name := range names {
		raw := remotes[name]
		normalized, ok := NormalizeGitRemote(raw)
		if !ok {
			continue
		}
		if _, exists := byRemote[normalized]; !exists {
			byRemote[normalized] = RemoteSelection{
				Resolution: ProjectResolutionResolved,
				Name:       name,
				Raw:        raw,
				Normalized: normalized,
			}
		}
	}

	switch len(byRemote) {
	case 0:
		return RemoteSelection{Resolution: ProjectResolutionUnknown}
	case 1:
		for _, selection := range byRemote {
			return selection
		}
	default:
		return RemoteSelection{Resolution: ProjectResolutionAmbiguous}
	}
	return RemoteSelection{Resolution: ProjectResolutionUnknown}
}

func ResolveProjectReference(
	input ProjectIdentityInput,
	scope IdentityScope,
) ProjectReference {
	reference := ProjectReference{
		ProjectKey:   projectLabelKey(scope, input.DisplayLabel),
		DisplayLabel: safeProjectMetadata(input.DisplayLabel),
		Resolution:   ProjectResolutionUnknown,
		Worktree: WorktreeReference{
			Relationship: input.WorktreeKind,
		},
		Checkout: CheckoutReference{State: CheckoutUnknown},
	}
	if reference.Worktree.Relationship == "" {
		reference.Worktree.Relationship = WorktreeUnknown
	}
	if !validWorktreeRelationship(reference.Worktree.Relationship) {
		reference.Worktree.Relationship = WorktreeUnknown
	}
	if input.Detached {
		reference.Checkout.State = CheckoutDetached
	} else if branch := safeProjectMetadata(input.GitBranch); branch != "" {
		reference.Checkout.State = CheckoutBranch
		reference.Checkout.Branch = branch
	}
	if reference.Worktree.Relationship == WorktreeNone {
		reference.Checkout = CheckoutReference{State: CheckoutUnknown}
	}

	normalizedRoot, hasRoot := NormalizeStoredRootPath(projectRootPath(input.RootPath, input.WorktreeRootPath))
	hasLocalScope := strings.TrimSpace(scope.ArchiveID) != "" &&
		strings.TrimSpace(scope.ArchiveSalt) != "" &&
		strings.TrimSpace(scope.MachineID) != ""
	rootKey := ""
	if hasRoot && hasLocalScope {
		rootKey = scopedProjectKey(
			"r1", "agentsview/root/v1", scope.ArchiveSalt,
			scope.ArchiveID, scope.MachineID, normalizedRoot,
		)
	}

	worktreeRoot := input.WorktreeRootPath
	actualWorktree := reference.Worktree.Relationship == WorktreeMain ||
		reference.Worktree.Relationship == WorktreeLinked
	if normalized, ok := NormalizeStoredRootPath(worktreeRoot); ok && actualWorktree && hasLocalScope {
		reference.Worktree.WorktreeKey = scopedProjectKey(
			"wt1", "agentsview/worktree/v1", scope.ArchiveSalt,
			scope.ArchiveID, scope.MachineID, normalized,
		)
	}
	hasRepositoryContext := strings.TrimSpace(input.RepositoryPath) != "" ||
		reference.Worktree.Relationship == WorktreeMain ||
		reference.Worktree.Relationship == WorktreeLinked
	localRepositoryKey := ""
	if hasRoot && hasLocalScope && hasRepositoryContext {
		normalizedRepository := projectRepositoryPath(normalizedRoot, input.RepositoryPath)
		localRepositoryKey = scopedProjectKey(
			"repo1", "agentsview/repository/root/v1", scope.ArchiveSalt,
			scope.ArchiveID, scope.MachineID, normalizedRepository,
		)
		reference.Worktree.RepositoryKey = localRepositoryKey
	}
	if input.RemoteSelection.Resolution == ProjectResolutionAmbiguous {
		reference.Resolution = ProjectResolutionAmbiguous
		return reference
	}

	normalizedRemote := input.RemoteSelection.Normalized
	if normalizedRemote == "" {
		normalizedRemote, _ = NormalizeGitRemote(input.GitRemote)
	}
	if normalizedRemote != "" {
		repositoryKey := scopedProjectKey("repo1", "agentsview/repository/git/v1", normalizedRemote)
		reference.Resolution = ProjectResolutionResolved
		reference.Identity = &ProjectIdentity{
			Key:              scopedProjectKey("p1", "agentsview/project/git/v1", normalizedRemote),
			Kind:             ProjectKindGitRemote,
			NormalizedRemote: normalizedRemote,
			RootKey:          rootKey,
			RepositoryKey:    repositoryKey,
		}
		reference.Worktree.RepositoryKey = repositoryKey
		return reference
	}

	if !hasRoot || !hasLocalScope {
		return reference
	}
	if localRepositoryKey == "" {
		return reference
	}
	reference.Resolution = ProjectResolutionResolved
	reference.Identity = &ProjectIdentity{
		Key: scopedProjectKey(
			"p1", "agentsview/project/root/v1", localRepositoryKey,
		),
		Kind:          ProjectKindMachineRoot,
		RootKey:       rootKey,
		RepositoryKey: localRepositoryKey,
	}
	return reference
}

// ProjectRepositoryPath returns the stored path used for a local repository key.
func ProjectRepositoryPath(rootPath, worktreeRootPath, repositoryPath string) string {
	root := projectRootPath(rootPath, worktreeRootPath)
	if _, ok := NormalizeStoredRootPath(root); !ok {
		return ""
	}
	if _, ok := NormalizeStoredRootPath(repositoryPath); ok {
		return repositoryPath
	}
	return root
}

func projectRootPath(rootPath, worktreeRootPath string) string {
	if rootPath == "" {
		return worktreeRootPath
	}
	return rootPath
}

func projectRepositoryPath(normalizedRoot, repositoryPath string) string {
	if repository, ok := NormalizeStoredRootPath(repositoryPath); ok {
		return repository
	}
	return normalizedRoot
}

// AggregateIdentityScope derives a deterministic private label-key scope for
// an unselected shared-store dashboard. Per-observation project identities
// remain archive-scoped; only aggregate catalog keys use this synthetic scope.
func AggregateIdentityScope(scopes []IdentityScope) IdentityScope {
	parts := make([]string, 0, len(scopes)*2)
	for _, scope := range scopes {
		if strings.TrimSpace(scope.ArchiveID) == "" ||
			strings.TrimSpace(scope.ArchiveSalt) == "" {
			continue
		}
		parts = append(parts, scope.ArchiveID+"\x00"+scope.ArchiveSalt)
	}
	if len(parts) == 0 {
		return IdentityScope{}
	}
	sort.Strings(parts)
	return IdentityScope{
		ArchiveID: scopedProjectKey(
			"as1", append([]string{"agentsview/archive-set/v1"}, parts...)...,
		),
		ArchiveSalt: scopedProjectKey(
			"ass1", append([]string{"agentsview/archive-set-salt/v1"}, parts...)...,
		),
	}
}

// LegacySharedStoreIdentityScope provides a deterministic response scope for
// PostgreSQL and ClickHouse stores populated before source archive identities were
// published. Shared-store catalog keys are response-scoped selectors, not
// durable project identities; this fallback prevents unrelated labels from
// collapsing without scanning or mutating legacy session rows.
func LegacySharedStoreIdentityScope() IdentityScope {
	return IdentityScope{
		ArchiveID: scopedProjectKey(
			"as1", "agentsview/shared-store/legacy/v1",
		),
		ArchiveSalt: scopedProjectKey(
			"ass1", "agentsview/shared-store/legacy-salt/v1",
		),
	}
}

func ResolveProjectReferenceFromObservation(
	obs ProjectIdentityObservation,
	archiveScope IdentityScope,
) ProjectReference {
	selection := RemoteSelection{Resolution: obs.RemoteResolution}
	if normalized, ok := NormalizeGitRemote(obs.GitRemote); ok {
		selection.Name = obs.GitRemoteName
		selection.Raw = obs.GitRemote
		selection.Normalized = normalized
		if selection.Resolution == "" ||
			selection.Resolution == ProjectResolutionUnknown {
			selection.Resolution = ProjectResolutionResolved
		}
	}
	archiveScope.MachineID = obs.Machine
	return ResolveProjectReference(ProjectIdentityInput{
		DisplayLabel:     obs.Project,
		RootPath:         obs.RootPath,
		GitRemote:        obs.GitRemote,
		GitRemoteName:    obs.GitRemoteName,
		RemoteSelection:  selection,
		RepositoryPath:   obs.RepositoryPath,
		WorktreeName:     obs.WorktreeName,
		WorktreeRootPath: obs.WorktreeRootPath,
		WorktreeKind:     obs.WorktreeRelationship,
		GitBranch:        obs.GitBranch,
		Detached:         obs.CheckoutState == CheckoutDetached,
	}, archiveScope)
}

func scopedProjectKey(prefix string, parts ...string) string {
	h := sha256.New()
	var size [4]byte
	for _, part := range parts {
		binary.BigEndian.PutUint32(size[:], uint32(len(part)))
		_, _ = h.Write(size[:])
		_, _ = h.Write([]byte(part))
	}
	return prefix + ":sha256:" + hex.EncodeToString(h.Sum(nil))
}

func projectLabelKey(scope IdentityScope, label string) string {
	if strings.TrimSpace(scope.ArchiveID) == "" ||
		strings.TrimSpace(scope.ArchiveSalt) == "" {
		return ""
	}
	return scopedProjectKey(
		"pl1", "agentsview/project-label/v1", scope.ArchiveSalt,
		scope.ArchiveID, label,
	)
}

func safeProjectMetadata(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || strings.HasPrefix(value, "/") ||
		strings.HasPrefix(value, `\`) || filepath.IsAbs(value) ||
		looksWindowsDrivePath(value) ||
		looksURLScheme(value) {
		return ""
	}
	return value
}

func looksURLScheme(value string) bool {
	colon := strings.IndexByte(value, ':')
	if colon <= 0 {
		return false
	}
	for i, char := range value[:colon] {
		if (char >= 'a' && char <= 'z') ||
			(char >= 'A' && char <= 'Z') ||
			(i > 0 && ((char >= '0' && char <= '9') || char == '+' || char == '-' || char == '.')) {
			continue
		}
		return false
	}
	rest := value[colon+1:]
	for _, char := range rest {
		return !unicode.IsSpace(char)
	}
	return true
}

func SafeProjectDisplayLabel(value string) string {
	return safeProjectMetadata(value)
}

func ProjectMapForWire(
	projects map[string]ProjectMapEntry,
) map[string]ProjectMapEntry {
	out := make(map[string]ProjectMapEntry, len(projects))
	labels := make([]string, 0, len(projects))
	for rawLabel := range projects {
		labels = append(labels, rawLabel)
	}
	sort.Strings(labels)
	for _, rawLabel := range labels {
		entry := projects[rawLabel]
		entry.DisplayLabel = safeProjectMetadata(rawLabel)
		key := entry.ProjectKey
		if key == "" {
			continue
		}
		out[key] = entry
	}
	return out
}

func ProjectKeyForEntry(entry ProjectMapEntry) string {
	return entry.ProjectKey
}

func validWorktreeRelationship(value WorktreeRelationship) bool {
	switch value {
	case WorktreeMain, WorktreeLinked, WorktreeNone, WorktreeUnknown:
		return true
	default:
		return false
	}
}

func NormalizeRootPath(raw string) (normalized string, ok bool, err error) {
	if strings.TrimSpace(raw) == "" || strings.Contains(raw, "://") {
		return "", false, nil
	}
	if looksWindowsDrivePath(raw) {
		normalized := normalizeWindowsDriveRootPath(raw)
		if runtime.GOOS == "windows" {
			if resolved, ok := resolveLiveRootPath(normalized); ok {
				return resolved, true, nil
			}
		}
		return normalized, true, nil
	}
	if looksRemotePrefixed(raw) {
		return "", false, nil
	}
	if !filepath.IsAbs(raw) {
		return "", false, nil
	}
	cleaned := filepath.Clean(raw)
	resolved := cleaned
	if !IsAutomountNamespacePath(runtime.GOOS, cleaned) {
		resolved, err = filepath.EvalSymlinks(cleaned)
		if err != nil && !os.IsNotExist(err) {
			return "", false, err
		}
		if err != nil {
			resolved = cleaned
		}
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", false, err
	}
	return filepath.Clean(abs), true, nil
}

// NormalizeStoredRootPath normalizes an archived path without filesystem access.
// Keys for POSIX paths containing backslashes or edge whitespace change within
// existing export versions.
func NormalizeStoredRootPath(raw string) (normalized string, ok bool) {
	if strings.TrimSpace(raw) == "" || strings.Contains(raw, "://") {
		return "", false
	}
	if looksWindowsDrivePath(raw) {
		return normalizeWindowsDriveRootPath(raw), true
	}
	if looksRemotePrefixed(raw) {
		return "", false
	}
	if strings.HasPrefix(raw, "/") {
		cleaned := path.Clean(raw)
		return cleaned, true
	}
	if !filepath.IsAbs(raw) {
		return "", false
	}
	cleaned := filepath.Clean(raw)
	return filepath.ToSlash(cleaned), true
}

func BuildProjectIdentity(input ProjectIdentityInput) StoredProjectIdentity {
	if normalized, ok := NormalizeGitRemote(input.GitRemote); ok {
		return StoredProjectIdentity{
			Key:              projectIdentityKey(ProjectIdentityKeySourceGitRemote, normalized),
			KeySource:        ProjectIdentityKeySourceGitRemote,
			NormalizedRemote: normalized,
		}
	}
	if input.GitRemote == "" && input.WorktreeRootPath != "" {
		input.RootPath = input.WorktreeRootPath
	}
	if normalized, ok, err := NormalizeRootPath(input.RootPath); err == nil && ok {
		return StoredProjectIdentity{
			Key:          projectIdentityKey(ProjectIdentityKeySourceRootPath, normalized),
			KeySource:    ProjectIdentityKeySourceRootPath,
			RootPath:     normalized,
			MachineLocal: true,
		}
	}
	return StoredProjectIdentity{}
}

func BuildStoredProjectIdentity(input ProjectIdentityInput) StoredProjectIdentity {
	if normalized, ok := NormalizeGitRemote(input.GitRemote); ok {
		return StoredProjectIdentity{
			Key:              projectIdentityKey(ProjectIdentityKeySourceGitRemote, normalized),
			KeySource:        ProjectIdentityKeySourceGitRemote,
			NormalizedRemote: normalized,
		}
	}
	if input.GitRemote == "" && input.WorktreeRootPath != "" {
		input.RootPath = input.WorktreeRootPath
	}
	if normalized, ok := NormalizeStoredRootPath(input.RootPath); ok {
		return StoredProjectIdentity{
			Key:          projectIdentityKey(ProjectIdentityKeySourceRootPath, normalized),
			KeySource:    ProjectIdentityKeySourceRootPath,
			RootPath:     normalized,
			MachineLocal: true,
		}
	}
	return StoredProjectIdentity{}
}

func BuildProjectsMap(
	rowLabels []string,
	observations []ProjectIdentityObservation,
) map[string]ProjectMapEntry {
	return BuildProjectsMapWithScope(rowLabels, observations, IdentityScope{})
}

// ProjectCatalogIdentity returns a detached identity suitable for a
// response-level project catalog. Remote-backed catalog entries omit the
// machine-local root; complete root facts remain on session references.
func ProjectCatalogIdentity(identity *ProjectIdentity) *ProjectIdentity {
	if identity == nil {
		return nil
	}
	copied := *identity
	if copied.Kind == ProjectKindGitRemote {
		copied.RootKey = ""
	}
	return &copied
}

func BuildProjectsMapWithScope(
	rowLabels []string,
	observations []ProjectIdentityObservation,
	archiveScope IdentityScope,
) map[string]ProjectMapEntry {
	out := make(map[string]ProjectMapEntry, len(rowLabels))
	for _, label := range rowLabels {
		if _, exists := out[label]; !exists {
			out[label] = ProjectMapEntry{
				ProjectKey: projectLabelKey(archiveScope, label),
				Resolution: ProjectResolutionUnknown,
			}
		}
	}

	type candidate struct {
		identity ProjectIdentity
	}
	grouped := map[string]map[string]candidate{}
	ambiguous := map[string]bool{}
	for _, obs := range observations {
		scope := archiveScope
		if obs.SourceArchiveID != "" && obs.SourceArchiveSalt != "" {
			scope.ArchiveID = obs.SourceArchiveID
			scope.ArchiveSalt = obs.SourceArchiveSalt
		}
		entry := out[obs.Project]
		if entry.ProjectKey == "" {
			entry.ProjectKey = projectLabelKey(scope, obs.Project)
			out[obs.Project] = entry
		}
		if obs.RemoteResolution == ProjectResolutionAmbiguous {
			ambiguous[obs.Project] = true
			continue
		}
		reference := ResolveProjectReferenceFromObservation(obs, scope)
		if reference.Resolution == ProjectResolutionAmbiguous {
			ambiguous[obs.Project] = true
			continue
		}
		if reference.Identity == nil {
			continue
		}
		identity := *ProjectCatalogIdentity(reference.Identity)
		if _, ok := grouped[obs.Project]; !ok {
			grouped[obs.Project] = map[string]candidate{}
		}
		grouped[obs.Project][identity.Key] = candidate{identity: identity}
	}
	for project, candidates := range grouped {
		projectKey := out[project].ProjectKey
		if ambiguous[project] {
			out[project] = ProjectMapEntry{
				ProjectKey: projectKey, Resolution: ProjectResolutionAmbiguous,
			}
			continue
		}
		switch len(candidates) {
		case 0:
			out[project] = ProjectMapEntry{
				ProjectKey: projectKey, Resolution: ProjectResolutionUnknown,
			}
		case 1:
			for _, c := range candidates {
				identity := c.identity
				out[project] = ProjectMapEntry{
					ProjectKey: projectKey, Resolution: ProjectResolutionResolved,
					Identity: &identity,
				}
			}
		default:
			out[project] = ProjectMapEntry{
				ProjectKey: projectKey, Resolution: ProjectResolutionAmbiguous,
			}
		}
	}
	for project := range ambiguous {
		if _, exists := grouped[project]; !exists {
			out[project] = ProjectMapEntry{
				ProjectKey: out[project].ProjectKey,
				Resolution: ProjectResolutionAmbiguous,
			}
		}
	}
	return out
}

func projectIdentityKey(source, normalized string) string {
	sum := sha256.Sum256([]byte(source + "\n" + normalized))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func looksRemotePrefixed(path string) bool {
	colon := strings.Index(path, ":")
	if colon <= 0 {
		return false
	}
	prefix := path[:colon]
	return !strings.ContainsAny(prefix, `/\`)
}

func looksWindowsDrivePath(path string) bool {
	if len(path) < 3 || path[1] != ':' {
		return false
	}
	drive := path[0]
	if (drive < 'A' || drive > 'Z') && (drive < 'a' || drive > 'z') {
		return false
	}
	return path[2] == '\\' || path[2] == '/'
}

type scpAuthorityAction int

const (
	scpAuthorityNone scpAuthorityAction = iota
	scpAuthorityStrip
	scpAuthorityReject
)

func splitSCPGitRemote(raw string) (host, repoPath string, ok bool) {
	firstColon := strings.IndexByte(raw, ':')
	if firstColon <= 0 {
		return "", "", false
	}
	before := raw[:firstColon]
	if strings.ContainsAny(before, `/\?#`) {
		return "", "", false
	}
	rest := raw[firstColon+1:]
	if rest == "" {
		return "", "", false
	}

	_, hostAfterAt, hasAt := strings.CutLast(before, "@")
	beforeIsDotted := !hasAt && isDottedHostname(before)

	// Detect credential-bearing userinfo or ambiguous second '@host:path'
	// authorities after the first ':'. Unambiguous user:pass@host:path
	// credentials are stripped; ambiguous forms fail closed so secrets are
	// never retained and repositories are never misattributed to another host.
	if candHost, candPath, action := inspectSCPAuthorityAfterColon(rest, hasAt, beforeIsDotted); action != scpAuthorityNone {
		if action == scpAuthorityReject {
			return "", "", false
		}
		return candHost, candPath, true
	}

	// Reject incomplete credential-only forms without a ':repoPath' suffix,
	// such as user:token@example.com, user:pa/ss@example.com,
	// user:pa/ss#suffix@example.com, or alice@example.net:secret@example.com.
	// When user@host: is already established and a path separator precedes '@',
	// a dotted suffix like git@example.com:org/repo@release.dev is a repo path.
	if beforeAt, afterAt, found := strings.CutLast(rest, "@"); found && beforeAt != "" &&
		!isAfterGitQueryOrFragment(rest, hasAt, len(beforeAt)) &&
		!strings.Contains(afterAt, ":") {
		if hasAt {
			if !strings.ContainsAny(beforeAt, `/\?#`) && isDottedHostname(afterAt) {
				return "", "", false
			}
		} else if isDottedHostname(afterAt) || (!strings.ContainsAny(beforeAt, `/\?#`) && !strings.ContainsAny(afterAt, `/\?#`)) {
			return "", "", false
		}
	}

	if hasAt {
		if hostAfterAt == "" {
			return "", "", false
		}
		return hostAfterAt, rest, true
	}
	return before, rest, true
}

func inspectSCPAuthorityAfterColon(rest string, hasAt, beforeIsDotted bool) (host, repoPath string, action scpAuthorityAction) {
	for _, requireDot := range []bool{true, false} {
		search := rest
		for {
			beforeAt, _, found := strings.CutLast(search, "@")
			if !found || beforeAt == "" {
				break
			}
			at := len(beforeAt)
			search = beforeAt
			if isAfterGitQueryOrFragment(rest, hasAt, at) {
				continue
			}
			candHost, candPath, hasColon := strings.Cut(rest[at+1:], ":")
			if !hasColon || candHost == "" {
				continue
			}
			var matched bool
			if requireDot {
				matched = isDottedHostname(candHost)
			} else {
				matched = isValidShortSCPHost(candHost)
			}
			if !matched {
				continue
			}
			cleanPath := candPath
			if suffix := strings.IndexAny(cleanPath, "?#"); suffix >= 0 {
				cleanPath = cleanPath[:suffix]
			}
			// Reject credentials whose repository path is empty (e.g.
			// user:secret@example.com: or user:secret@example.com:?x=1).
			if cleanPath == "" {
				return "", "", scpAuthorityReject
			}
			// Fail closed when '?' query parameters without a '.git' boundary
			// precede '@host:path' (ambiguous between forge:repo?next=git@host:p
			// and user:pass?k=v@host:p).
			if hasAmbiguousQueryBeforeAt(beforeAt) {
				return "", "", scpAuthorityReject
			}
			// Fail closed on ambiguous double-authority forms:
			// - '@' already appeared before the first ':'
			// - a dotted prefix has '/' before '@host:path'
			// - a short replacement host follows a dotted prefix or '/'
			if hasAt ||
				(beforeIsDotted && (!requireDot || strings.ContainsAny(beforeAt, `/\`))) ||
				(!requireDot && strings.ContainsAny(beforeAt, `/\`)) {
				return "", "", scpAuthorityReject
			}
			return candHost, candPath, scpAuthorityStrip
		}
	}
	return "", "", scpAuthorityNone
}

func isAfterGitQueryOrFragment(rest string, hasAt bool, at int) bool {
	prefix := rest[:at]
	for i := range len(prefix) {
		if prefix[i] != '?' && prefix[i] != '#' {
			continue
		}
		pre := prefix[:i]
		if !strings.HasSuffix(strings.ToLower(pre), ".git") {
			continue
		}
		// Only treat ".git?" / ".git#" as a repository query/fragment boundary
		// after an established user@host: prefix or a preceding @host:path,
		// so passwords like user:secret.git#suffix@example.com:Org/Repo.git
		// are never mistaken for repository paths.
		if hasAt || strings.Contains(pre, "@") {
			return true
		}
	}
	return false
}

func hasAmbiguousQueryBeforeAt(beforeAt string) bool {
	for i := range len(beforeAt) {
		if beforeAt[i] == '?' && strings.Contains(beforeAt[i+1:], "=") {
			return true
		}
	}
	return false
}

func isValidShortSCPHost(host string) bool {
	if host == "" || strings.ContainsAny(host, `/\?#`+" \t\r\n@:") {
		return false
	}
	return hasASCIILetterOrDot(host)
}

func isHostnameLabelChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-'
}

func isDottedHostname(host string) bool {
	if host == "" || strings.ContainsAny(host, `/\?#`+" \t\r\n@:") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return true
	}
	trimmed := strings.TrimSuffix(host, ".")
	labels := strings.Split(trimmed, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			if !isHostnameLabelChar(label[i]) {
				return false
			}
		}
	}
	tld := strings.ToLower(labels[len(labels)-1])
	if len(tld) < 2 || tld == "git" {
		return false
	}
	for i := range len(tld) {
		if tld[i] < 'a' || tld[i] > 'z' {
			return false
		}
	}
	return true
}

func hasASCIILetterOrDot(s string) bool {
	for i := range len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '.' {
			return true
		}
	}
	return false
}

func normalizeWindowsDriveRootPath(raw string) string {
	normalized := strings.ReplaceAll(raw, "\\", "/")
	drive := strings.ToUpper(normalized[:1]) + normalized[1:2]
	rest := path.Clean("/" + strings.TrimLeft(normalized[2:], "/"))
	if rest == "/" {
		return drive + "/"
	}
	return drive + rest
}

// IsAutomountNamespacePath reports whether p lies inside a macOS
// automounter namespace (/home, /net, /Network/Servers). On darwin, merely
// stat'ing such a path wakes automountd, which resolves the map through
// opendirectoryd, and negative results are not cached. Live capture skips
// filesystem resolution for these paths and uses the cleaned path directly.
// goos is a parameter so the predicate is testable off-darwin.
func IsAutomountNamespacePath(goos, p string) bool {
	if goos != "darwin" {
		return false
	}
	// Comparison folds case: the startup volume is case-insensitive by
	// default, so /HOME/x resolves to the same autofs map as /home/x.
	p = strings.ToLower(trimDataVolumePrefix(p))
	for _, ns := range [...]string{"/home", "/net", "/network/servers"} {
		if p == ns || strings.HasPrefix(p, ns+"/") {
			return true
		}
	}
	if set := registeredAutomountPrefixes.Load(); set != nil &&
		matchAutomountPrefixes(p, set.folded) {
		return true
	}
	return false
}

// IsCanonicalAutomountNamespacePath reports whether p names an automounter
// namespace in its canonical spelling only — exact case, no data-volume
// prefix. IsAutomountNamespacePath accepts alternate spellings too; a caller
// that defers to a vetting layer which only examines canonical spellings
// (the parser's resolved-autofs probe) must use this narrower predicate, or
// alternate spellings would inherit a clearance they never received.
func IsCanonicalAutomountNamespacePath(goos, p string) bool {
	if goos != "darwin" {
		return false
	}
	for _, ns := range [...]string{"/home", "/net", "/Network/Servers"} {
		if p == ns || strings.HasPrefix(p, ns+"/") {
			return true
		}
	}
	if set := registeredAutomountPrefixes.Load(); set != nil &&
		matchAutomountPrefixes(p, set.canonical) {
		return true
	}
	return false
}

// automountPrefixSet holds autofs mount prefixes discovered from the live
// mount table, each with a trailing separator: canonical as reported, folded
// for the case-insensitive broad predicate.
type automountPrefixSet struct {
	canonical []string
	folded    []string
}

var registeredAutomountPrefixes atomic.Pointer[automountPrefixSet]

// RegisterAutomountPrefixes records autofs-managed mount prefixes discovered
// from the host's mount table (trailing separator, data-volume prefix
// already stripped). The fixed namespaces above cover macOS's default map
// entries; custom mounts such as /corp/home are host-specific and only
// discoverable live, and paths inside them must classify as automount so
// symlinked cwds, siblings, and gitfile targets cannot reach Lstat there.
func RegisterAutomountPrefixes(prefixes []string) {
	set := &automountPrefixSet{}
	for _, prefix := range prefixes {
		if prefix == "" {
			continue
		}
		set.canonical = append(set.canonical, prefix)
		set.folded = append(set.folded, strings.ToLower(prefix))
	}
	registeredAutomountPrefixes.Store(set)
}

// RegisteredAutomountPrefixes returns the currently registered canonical
// prefixes so tests can restore them after overriding.
func RegisteredAutomountPrefixes() []string {
	set := registeredAutomountPrefixes.Load()
	if set == nil {
		return nil
	}
	return slices.Clone(set.canonical)
}

func matchAutomountPrefixes(p string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(p, prefix) ||
			p+string(filepath.Separator) == prefix {
			return true
		}
	}
	return false
}

// dataVolumePrefix is the APFS data-volume mount point. Since macOS Catalina
// the writable system firmlinks user data there, so
// /System/Volumes/Data/Users/me/Documents is the physical spelling of
// ~/Documents and /System/Volumes/Data/home is the autofs home map.
// Firmlinks are not symlinks — Lstat reports a plain directory — so only
// lexical canonicalization can equate the two spellings.
const dataVolumePrefix = "/System/Volumes/Data"

// trimDataVolumePrefix strips the data-volume firmlink prefix so the
// physical spelling of a path compares equal to its canonical form. The
// prefix match folds case (the startup volume is case-insensitive by
// default) while the returned suffix keeps its original spelling. Purely
// lexical; never touches the filesystem.
func trimDataVolumePrefix(p string) string {
	lower := strings.ToLower(p)
	prefix := strings.ToLower(dataVolumePrefix)
	if lower == prefix {
		return "/"
	}
	if strings.HasPrefix(lower, prefix+"/") {
		return p[len(dataVolumePrefix):]
	}
	return p
}

// protectedUserDataDirs are home-relative locations macOS guards behind a TCC
// consent prompt. Reading a file under one of them from a bundled app makes
// macOS attribute the request to the bundle and ask the user for access, so a
// first sync that probes recorded working directories produces prompts the
// user has no way to connect to anything they did.
var protectedUserDataDirs = [...]string{
	"Desktop",
	"Documents",
	"Downloads",
	"Movies",
	"Music",
	"Pictures",
	// Cloud providers publish their files as File Provider domains under
	// Library/CloudStorage (Dropbox, OneDrive, Google Drive, Box); iCloud
	// Drive uses Library/Mobile Documents. Both prompt on first access.
	"Library/CloudStorage",
	"Library/Mobile Documents",
	// Dropbox keeps ~/Dropbox pointing into its File Provider domain, so a
	// recorded working directory names it without mentioning CloudStorage.
	"Dropbox",
}

// IsProtectedUserDataPath reports whether p lies inside a macOS TCC-protected
// user data location under home. Passive discovery skips these paths so
// importing an archive cannot trigger consent prompts; the user opts in with
// scan_protected_paths when they want Git-derived identity there instead.
//
// Comparison folds case because the startup volume is case-insensitive by
// default, so a working directory recorded as ~/documents names the protected
// folder just as ~/Documents does. goos and home are parameters so the
// predicate is testable off-darwin.
func IsProtectedUserDataPath(goos, home, p string) bool {
	if goos != "darwin" || strings.TrimSpace(home) == "" || !filepath.IsAbs(p) {
		return false
	}
	// Strip the data-volume firmlink prefix from both sides so the
	// physical spelling (/System/Volumes/Data/Users/...) matches a home
	// recorded in either form. Comparison folds case afterwards because
	// the startup volume is case-insensitive by default.
	cleaned := strings.ToLower(trimDataVolumePrefix(filepath.Clean(p)))
	for _, dir := range protectedUserDataDirs {
		root := strings.ToLower(filepath.Join(
			trimDataVolumePrefix(filepath.Clean(home)),
			filepath.FromSlash(dir),
		))
		if cleaned == root ||
			strings.HasPrefix(cleaned, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// mountedVolumesRoot is where macOS mounts removable and network volumes.
// Reading a file on one makes macOS ask for Removable Volumes or Network
// Volumes access. A process started by launchd on a machine with nobody at
// the console blocks in that read indefinitely, because the prompt is never
// answered.
const mountedVolumesRoot = "/Volumes"

// IsMountedVolumePath reports whether p lies on a volume mounted under
// /Volumes on macOS. /Volumes itself is a plain directory on the startup
// volume and stays unguarded; only /Volumes/<name> and below count. The
// startup volume's own entry there (a symlink to /) is matched too: telling
// it apart would need an Lstat, and a session recorded under that spelling
// only loses Git detail. Comparison is lexical and folds case like
// IsProtectedUserDataPath.
func IsMountedVolumePath(goos, p string) bool {
	if goos != "darwin" || !filepath.IsAbs(p) {
		return false
	}
	cleaned := strings.ToLower(trimDataVolumePrefix(filepath.Clean(p)))
	prefix := strings.ToLower(mountedVolumesRoot) + string(filepath.Separator)
	return len(cleaned) > len(prefix) && strings.HasPrefix(cleaned, prefix)
}

// maxProtectedPathLinkHops bounds symlink resolution in
// ResolvesIntoProtectedUserDataPath. Hitting the bound treats the path as
// protected, so a link loop fails toward skipping the probe rather than
// looping forever or letting the caller resolve the loop itself.
const maxProtectedPathLinkHops = 40

// LocalPathProbeClass classifies whether passive discovery may touch a local
// path on disk. Safe paths may be probed. Protected paths raise a macOS TCC
// consent prompt and may only be probed under an explicit user opt-in; they
// cover the guarded folders under home and volumes mounted under /Volumes.
// Automount-namespace paths wake automountd on any stat and must never be
// probed, opt-in or not — the two unsafe classes exist so callers cannot
// treat one override as permission for the other.
type LocalPathProbeClass int

const (
	LocalPathProbeSafe LocalPathProbeClass = iota
	LocalPathProbeProtectedUserData
	LocalPathProbeAutomountNamespace
)

// ClassifyLocalPathProbe classifies p for passive probing once symlinks are
// followed. IsProtectedUserDataPath and IsAutomountNamespacePath compare
// lexically, so a working directory like ~/code/proj where ~/code links into
// ~/Documents or /home would pass them and the caller's own Stat or
// EvalSymlinks would then reach into the guarded location. This walk resolves
// one component at a time and checks every candidate lexically before
// touching it with Lstat, so answering the question never enters a protected
// folder or wakes the automounter itself. Unresolvable links classify as
// protected; a missing path component means nothing beyond it can be opened,
// so the remainder is safe.
//
// scanProtected mirrors the caller's protected-folder opt-in: when set, the
// walk continues resolving through protected prefixes — Lstat inside them is
// exactly what the caller is about to do anyway — so a symlink hidden behind
// ~/Documents that leads into an automounter namespace still classifies as
// automount. The opt-in lifts consent prompts, never automountd wakeups.
// Without it the walk stops at the first protected candidate, untouched.
func ClassifyLocalPathProbe(
	goos, home, p string, scanProtected bool,
) LocalPathProbeClass {
	if goos != "darwin" || !filepath.IsAbs(p) {
		return LocalPathProbeSafe
	}
	// Classify a literal automount input before resolving home, so a
	// caller probing /home paths never pays for home resolution at all.
	if IsAutomountNamespacePath(goos, filepath.Clean(p)) {
		return LocalPathProbeAutomountNamespace
	}
	return classifyLocalPathProbe(
		goos, probeHomesFor(goos, home), p, 0, scanProtected,
	)
}

// probeHomesCache memoizes probeHomesFor per (goos, home): home never changes
// within a process, and classification runs for every session parse and
// identity-cache miss, so resolving home's symlinks each call is waste.
var probeHomesCache sync.Map

// probeHomesFor returns home plus its symlink-resolved form for lexical
// comparison: once the classification walk hops through a link, it continues
// on resolved prefixes, and a home behind a symlinked ancestor (e.g.
// /var -> /private/var) would never match the unresolved form. Resolution
// walks component-by-component and aborts if any candidate lands in an
// automounter namespace, so a home under /home, or linked through /net,
// never wakes automountd. An unresolvable home leaves the protected checks
// comparing the raw form only.
func probeHomesFor(goos, home string) []string {
	home = strings.TrimSpace(home)
	if home == "" || !filepath.IsAbs(home) {
		return nil
	}
	key := goos + "\x00" + home
	if cached, ok := probeHomesCache.Load(key); ok {
		homes, _ := cached.([]string)
		return homes
	}
	homes := []string{home}
	if resolved, ok := resolvePathAvoidingAutomount(goos, home, 0); ok &&
		filepath.Clean(resolved) != filepath.Clean(home) {
		homes = append(homes, resolved)
	}
	probeHomesCache.Store(key, homes)
	return homes
}

// resolvePathAvoidingAutomount resolves p's symlinks one component at a
// time, refusing (ok=false) as soon as any candidate lies inside a macOS
// automounter namespace so the resolution itself never wakes automountd.
// Unresolvable paths also report ok=false; callers fall back to the raw form.
func resolvePathAvoidingAutomount(
	goos, p string, hops int,
) (resolved string, ok bool) {
	if hops > maxProtectedPathLinkHops {
		return "", false
	}
	if IsAutomountNamespacePath(goos, filepath.Clean(p)) {
		return "", false
	}
	// Raw components with kernel-order ".." handling, mirroring
	// classifyLocalPathProbe: current never contains a symlink, so
	// Dir(current) is the correct physical parent.
	rest := splitRawPathComponents(p)
	current := string(filepath.Separator)
	for i, component := range rest {
		if component == "" || component == "." {
			continue
		}
		if component == ".." {
			current = filepath.Dir(current)
			continue
		}
		next := filepath.Join(current, component)
		if IsAutomountNamespacePath(goos, next) {
			return "", false
		}
		info, err := osLstat(next)
		if err != nil {
			return "", false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(next)
			if err != nil {
				return "", false
			}
			return resolvePathAvoidingAutomount(
				goos, spliceLinkTarget(current, target, rest[i+1:]), hops+1,
			)
		}
		current = next
	}
	return current, true
}

// consentGatedPath reports whether reading p raises a macOS consent prompt:
// a protected folder under any of homes, or a volume mounted under /Volumes.
func consentGatedPath(goos string, homes []string, p string) bool {
	if IsMountedVolumePath(goos, p) {
		return true
	}
	for _, home := range homes {
		if IsProtectedUserDataPath(goos, home, p) {
			return true
		}
	}
	return false
}

// osLstat is indirected through a var so tests can assert the resolver never
// touches a namespace it must stay out of. Production code always uses
// os.Lstat via this binding.
var osLstat = os.Lstat

func classifyLocalPathProbe(
	goos string, homes []string, p string, hops int, scanProtected bool,
) LocalPathProbeClass {
	if hops > maxProtectedPathLinkHops {
		return LocalPathProbeProtectedUserData
	}
	// Fast-path lexical checks on the cleaned form; they can only miss
	// (".." may collapse a guarded midpoint away), and the component walk
	// below re-checks every candidate in traversal order.
	cleaned := filepath.Clean(p)
	if IsAutomountNamespacePath(goos, cleaned) {
		return LocalPathProbeAutomountNamespace
	}
	if !scanProtected && consentGatedPath(goos, homes, cleaned) {
		return LocalPathProbeProtectedUserData
	}
	// Walk raw components in traversal order. current never contains a
	// symlink (each hop restarts the walk on the spliced remainder), so a
	// ".." component resolves to Dir(current) exactly as the kernel would;
	// collapsing ".." lexically up front instead would drop unresolved
	// components — home/q/../x with q linked into Documents classifies as
	// home/x while real resolution reaches Documents/x.
	sawProtected := false
	rest := splitRawPathComponents(p)
	current := string(filepath.Separator)
	for i, component := range rest {
		if component == "" || component == "." {
			continue
		}
		if component == ".." {
			current = filepath.Dir(current)
			continue
		}
		next := filepath.Join(current, component)
		if IsAutomountNamespacePath(goos, next) {
			return LocalPathProbeAutomountNamespace
		}
		if consentGatedPath(goos, homes, next) {
			if !scanProtected {
				return LocalPathProbeProtectedUserData
			}
			sawProtected = true
		}
		info, err := osLstat(next)
		if err != nil {
			return classWithProtected(LocalPathProbeSafe, sawProtected)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(next)
			if err != nil {
				return LocalPathProbeProtectedUserData
			}
			class := classifyLocalPathProbe(
				goos, homes,
				spliceLinkTarget(current, target, rest[i+1:]),
				hops+1, scanProtected,
			)
			return classWithProtected(class, sawProtected)
		}
		current = next
	}
	return classWithProtected(LocalPathProbeSafe, sawProtected)
}

// classWithProtected upgrades a safe result to protected when the walk
// traversed a protected prefix on the way: reaching the final target still
// passes through the guarded folder. Automount always wins — it must stay
// refused even under the protected-folder opt-in.
func classWithProtected(
	class LocalPathProbeClass, sawProtected bool,
) LocalPathProbeClass {
	if class == LocalPathProbeSafe && sawProtected {
		return LocalPathProbeProtectedUserData
	}
	return class
}

// spliceLinkTarget rebuilds the unresolved remainder of a walk after a
// symlink hop. It concatenates without filepath.Join so "." and ".."
// components survive for the restarted walk to resolve in traversal order.
// A relative target resolves against current, the link's fully resolved
// parent directory.
func spliceLinkTarget(current, target string, rest []string) string {
	sep := string(filepath.Separator)
	base := target
	if !filepath.IsAbs(target) {
		base = current + sep + target
	}
	if len(rest) == 0 {
		return base
	}
	return base + sep + strings.Join(rest, sep)
}

// splitRawPathComponents splits a path into raw components, preserving "."
// and ".." so the walk resolves them in traversal order. Empty components
// from doubled separators are kept and skipped by the walkers.
func splitRawPathComponents(p string) []string {
	return strings.Split(
		strings.TrimPrefix(p, string(filepath.Separator)),
		string(filepath.Separator),
	)
}

func resolveLiveRootPath(cleaned string) (string, bool) {
	if IsAutomountNamespacePath(runtime.GOOS, cleaned) {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(filepath.FromSlash(cleaned))
	if err != nil {
		return "", false
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", false
	}
	return filepath.ToSlash(filepath.Clean(abs)), true
}

// LocalRepositoryLabel names a repository without a usable remote, so its
// checkout path never leaves the machine.
const LocalRepositoryLabel = "Local repository"

// RepositoryTouchReference resolves a touched checkout into a catalog-safe
// reference: no project key, worktree, or checkout details. A checkout whose
// remote is missing or ambiguous is labeled LocalRepositoryLabel and keeps an
// opaque checkout identity, so distinct checkouts stay distinct.
func RepositoryTouchReference(obs ProjectIdentityObservation, scope IdentityScope) (ProjectReference, bool) {
	label := SafeProjectDisplayLabel(obs.Project)
	ref := ResolveProjectReferenceFromObservation(obs, scope)
	if _, ok := NormalizeGitRemote(obs.GitRemote); !ok || ref.Resolution == ProjectResolutionAmbiguous {
		label = LocalRepositoryLabel
		obs.GitRemote = ""
		obs.RemoteResolution = ProjectResolutionUnknown
		if obs.RepositoryPath == "" {
			obs.RepositoryPath = obs.RootPath
		}
		local := ResolveProjectReferenceFromObservation(obs, scope)
		ref.Identity = local.Identity
		if ref.Resolution != ProjectResolutionAmbiguous {
			ref.Resolution = local.Resolution
		}
	}
	if ref.Identity == nil || label == "" {
		return ProjectReference{}, false
	}
	return ProjectReference{DisplayLabel: label, Resolution: ref.Resolution, Identity: ProjectCatalogIdentity(ref.Identity)}, true
}

// WithholdLocalTouchEvidence makes touches fit for reporting and shared
// output. A stored touch records the checkout found on this machine when it
// was observed, and its keys may stand for several spellings of a folder, so
// nothing ties them to the folder the call ran in. A machine-root touch, or a
// touch whose remote was marked unknown, loses its identity and, if resolved,
// becomes unknown; any other remote touch keeps its remote. A resolved
// machine-root touch marked PathExact keeps its identity: its key names one
// folder spelling, and a local repository is identified by its folder.
func WithholdLocalTouchEvidence(refs []ProjectReference) {
	for i := range refs {
		exact := refs[i].PathExact && refs[i].Resolution == ProjectResolutionResolved
		if refs[i].Identity == nil || exact && refs[i].Identity.Kind == ProjectKindMachineRoot ||
			refs[i].Identity.Kind != ProjectKindMachineRoot && refs[i].Resolution != ProjectResolutionUnknown {
			continue
		}
		refs[i].LocalAncestorRootKeys = nil
		if refs[i].Resolution == ProjectResolutionResolved {
			refs[i].Resolution = ProjectResolutionUnknown
		}
		refs[i].Identity, refs[i].DisplayLabel = nil, LocalRepositoryLabel
	}
}
