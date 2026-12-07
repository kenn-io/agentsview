package parser

import (
	"errors"
	"path/filepath"
)

// DiscoveryScope identifies an unexamined part of a filesystem discovery.
// Root is the original configured root, not a replacement root for Path.
// Subtree protects descendants as well as Path when its contents are unknown.
type DiscoveryScope struct {
	Root    string
	Path    string
	Subtree bool
}

type scopedDiscoveryError struct {
	scope DiscoveryScope
	cause error
}

func (err scopedDiscoveryError) Error() string                   { return err.cause.Error() }
func (err scopedDiscoveryError) Unwrap() error                   { return err.cause }
func (err scopedDiscoveryError) incompleteScope() DiscoveryScope { return err.scope }

func incompleteDiscoveryScope(
	provider AgentType, scope DiscoveryScope, reason string, cause error,
) error {
	return scopedDiscoveryError{
		scope: scope,
		cause: incompleteDiscoveryError(provider, reason, cause),
	}
}

// IncompleteDiscoveryScopes returns bounded filesystem scopes only when every
// failure is localised. An opaque or mixed failure requires the caller to keep
// its original retry and deletion safeguards.
func IncompleteDiscoveryScopes(err error) ([]DiscoveryScope, bool) {
	const limit = 256
	pending := []error{err}
	var scopes []DiscoveryScope
	for len(pending) > 0 {
		next := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if next == nil {
			continue
		}
		if scoped, ok := next.(interface{ incompleteScope() DiscoveryScope }); ok {
			scope := scoped.incompleteScope()
			if scope.Root == "" || scope.Path == "" ||
				!reconciliationScopeWithinOrSame(
					cleanReconciliationScopeRoot(scope.Path), cleanReconciliationScopeRoot(scope.Root),
				) {
				return nil, false
			}
			scope.Path = filepath.Clean(scope.Path)
			covered := false
			for _, previous := range scopes {
				if samePath(previous.Root, scope.Root) &&
					(samePath(previous.Path, scope.Path) && (previous.Subtree || !scope.Subtree) ||
						previous.Subtree && pathUnderRoot(previous.Path, scope.Path)) {
					covered = true
					break
				}
			}
			if !covered {
				if len(scopes) == limit {
					return nil, false
				}
				scopes = append(scopes, scope)
			}
			continue
		}
		if joined, ok := next.(interface{ Unwrap() []error }); ok {
			children := joined.Unwrap()
			if len(children) == 0 {
				return nil, false
			}
			pending = append(pending, children...)
			continue
		}
		if wrapped, ok := next.(interface{ Unwrap() error }); ok {
			cause := wrapped.Unwrap()
			if cause == nil {
				return nil, false
			}
			pending = append(pending, cause)
			continue
		}
		return nil, false
	}
	return scopes, len(scopes) > 0
}

// SplitDiscoveryPermissionErrors partitions err into permission-denied
// discovery failures and all other discovery failures. When a discovery pass
// joins multiple per-root errors, permission-denied roots are returned in
// permScopes/permErr while unrelated failures stay in otherErr so callers can
// withhold absence authority for permission-denied roots without treating them
// as retryable transient failures.
func SplitDiscoveryPermissionErrors(err error) (permScopes []DiscoveryScope, permErr, otherErr error) {
	if err == nil {
		return nil, nil, nil
	}
	var walk func(error)
	walk = func(cur error) {
		if cur == nil {
			return
		}
		if joined, ok := cur.(interface{ Unwrap() []error }); ok {
			if _, isIncomplete := cur.(discoveryIncompleteError); !isIncomplete {
				children := joined.Unwrap()
				if len(children) > 0 {
					for _, child := range children {
						walk(child)
					}
					return
				}
			}
		}
		if scoped, ok := errors.AsType[scopedDiscoveryError](cur); ok {
			if IsPermissionError(cur) {
				permScopes = appendUniqueDiscoveryScope(permScopes, scoped.scope)
				permErr = errors.Join(permErr, cur)
			} else {
				otherErr = errors.Join(otherErr, cur)
			}
			return
		}
		if IsPermissionError(cur) {
			permErr = errors.Join(permErr, cur)
			return
		}
		otherErr = errors.Join(otherErr, cur)
	}
	walk(err)
	return permScopes, permErr, otherErr
}

func appendUniqueDiscoveryScope(scopes []DiscoveryScope, scope DiscoveryScope) []DiscoveryScope {
	if scope.Path == "" {
		return scopes
	}
	scope.Path = filepath.Clean(scope.Path)
	for _, existing := range scopes {
		if samePath(existing.Root, scope.Root) && samePath(existing.Path, scope.Path) && existing.Subtree == scope.Subtree {
			return scopes
		}
	}
	return append(scopes, scope)
}
