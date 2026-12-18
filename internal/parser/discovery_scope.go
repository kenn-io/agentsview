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
func (err scopedDiscoveryError) incompleteScopeCause() (DiscoveryScope, error) {
	return err.scope, err.cause
}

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
// joins multiple errors (directly or wrapped inside a discoveryIncompleteError
// or single-error wrapper), permission-denied causes are returned in
// permScopes/permErr while unrelated failures stay in otherErr so callers can
// withhold absence authority for permission-denied roots without hiding
// genuine failures.
func SplitDiscoveryPermissionErrors(err error) (permScopes []DiscoveryScope, permErr, otherErr error) {
	if err == nil {
		return nil, nil, nil
	}
	var walk func(cur error, inheritedScope *DiscoveryScope, inheritedIncomplete *DiscoveryIncompleteError)
	walk = func(cur error, inheritedScope *DiscoveryScope, inheritedIncomplete *DiscoveryIncompleteError) {
		if cur == nil {
			return
		}
		if scoped, ok := cur.(interface {
			incompleteScopeCause() (DiscoveryScope, error)
		}); ok {
			scope, cause := scoped.incompleteScopeCause()
			if discoveryErrorHasMultiChild(cause) {
				walk(cause, &scope, inheritedIncomplete)
				return
			}
			classifyDiscoveryLeaf(cur, &scope, inheritedIncomplete, &permScopes, &permErr, &otherErr)
			return
		}
		if inc, ok := cur.(interface {
			incompleteDiscoveryCause() (DiscoveryIncompleteError, error)
		}); ok {
			marker, cause := inc.incompleteDiscoveryCause()
			if discoveryErrorHasMultiChild(cause) {
				walk(cause, inheritedScope, &marker)
				return
			}
			classifyDiscoveryLeaf(cur, inheritedScope, nil, &permScopes, &permErr, &otherErr)
			return
		}
		if joined, ok := cur.(interface{ Unwrap() []error }); ok {
			children := joined.Unwrap()
			if len(children) > 0 {
				for _, child := range children {
					walk(child, inheritedScope, inheritedIncomplete)
				}
				return
			}
		}
		if wrapped, ok := cur.(interface{ Unwrap() error }); ok {
			inner := wrapped.Unwrap()
			if inner != nil && discoveryErrorHasMultiChild(inner) {
				walk(inner, inheritedScope, inheritedIncomplete)
				return
			}
		}
		classifyDiscoveryLeaf(cur, inheritedScope, inheritedIncomplete, &permScopes, &permErr, &otherErr)
	}
	walk(err, nil, nil)
	return permScopes, permErr, otherErr
}

// discoveryErrorHasMultiChild reports whether err contains a multi-error join
// (other than discoveryIncompleteError's marker+cause pair) or a nested
// scopedDiscoveryError anywhere in its unwrap chain.
func discoveryErrorHasMultiChild(err error) bool {
	for cur := err; cur != nil; {
		if _, ok := cur.(interface {
			incompleteScopeCause() (DiscoveryScope, error)
		}); ok {
			return true
		}
		if inc, ok := cur.(interface {
			incompleteDiscoveryCause() (DiscoveryIncompleteError, error)
		}); ok {
			_, cur = inc.incompleteDiscoveryCause()
			continue
		}
		if joined, ok := cur.(interface{ Unwrap() []error }); ok {
			return len(joined.Unwrap()) > 0
		}
		if wrapped, ok := cur.(interface{ Unwrap() error }); ok {
			cur = wrapped.Unwrap()
			continue
		}
		return false
	}
	return false
}

func classifyDiscoveryLeaf(
	cur error,
	inheritedScope *DiscoveryScope,
	inheritedIncomplete *DiscoveryIncompleteError,
	permScopes *[]DiscoveryScope,
	permErr *error,
	otherErr *error,
) {
	leaf := cur
	if inheritedIncomplete != nil {
		if _, hasInc := errors.AsType[DiscoveryIncompleteError](leaf); !hasInc {
			leaf = discoveryIncompleteError{
				incomplete: DiscoveryIncompleteError{
					Provider: inheritedIncomplete.Provider,
					Reason:   leaf.Error(),
				},
				cause: leaf,
			}
		}
	}
	var scope *DiscoveryScope
	if scoped, ok := errors.AsType[scopedDiscoveryError](leaf); ok {
		s := scoped.scope
		scope = &s
	} else if inheritedScope != nil {
		s := *inheritedScope
		scope = &s
		leaf = scopedDiscoveryError{scope: s, cause: leaf}
	}
	if IsPermissionError(leaf) {
		if scope != nil {
			*permScopes = appendUniqueDiscoveryScope(*permScopes, *scope)
		}
		*permErr = errors.Join(*permErr, leaf)
		return
	}
	*otherErr = errors.Join(*otherErr, leaf)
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
