package syncfixture

import "sync"

// Emitter records the scopes that a sync engine emits. It is safe for
// concurrent use.
type Emitter struct {
	mu     sync.Mutex
	scopes []string
}

// Emit records scope.
func (e *Emitter) Emit(scope string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.scopes = append(e.scopes, scope)
}

// Scopes returns the recorded scopes in the order they were emitted.
func (e *Emitter) Scopes() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string{}, e.scopes...)
}

// Reset forgets the recorded scopes.
func (e *Emitter) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.scopes = nil
}
