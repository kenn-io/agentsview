package postgres

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/friction"
)

// HostedStore is the explicit public identity boundary around physical queries.
// It deliberately does not embed Store: new capabilities require a mapping choice.
type HostedStore struct {
	physical     *Store
	core         *RawProjectionStore
	tenant       string
	cursor       *hostedCursorState
	readTx       *sql.Tx
	readRevision hostedRevision
	owner        *HostedStore
}

type hostedCursorState struct {
	mu  sync.RWMutex
	key [32]byte
}

// SetFrictionSeatPatterns configures the compiled [friction] seat_patterns
// applied when restoring trashed sessions into saved friction digests.
func (h *HostedStore) SetFrictionSeatPatterns(patterns []friction.SeatPattern) {
	h.physical.SetFrictionSeatPatterns(patterns)
}

var _ archivedb.Store = (*HostedStore)(nil)

type hostedRevision struct{ Identity, Selection, Corpus int64 }

type hostedReadScope uint8

const (
	hostedPublishedRead hostedReadScope = iota
	hostedAllRevisionsRead
)

var (
	ErrHostedIdentityChanged = errors.New("hosted identity changed during read; retry the request")
	ErrHostedCursor          = fmt.Errorf("invalid or expired hosted cursor: %w", listingdb.ErrInvalidCursor)
)

func newHostedAdapter(ctx context.Context, pg *sql.DB, tenant string) (*HostedStore, error) {
	var revisionTrigger bool
	if err := pg.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM pg_trigger t JOIN pg_proc p ON p.oid=t.tgfoid JOIN pg_language l ON l.oid=p.prolang
 WHERE t.tgrelid='sessions'::regclass AND t.tgname='hosted_legacy_revision'
 AND t.tgenabled='O' AND t.tgtype=29 AND t.tgqual IS NULL AND t.tgnargs=0
 AND t.tgattr='' AND NOT t.tgisinternal AND t.tgconstraint=0
 AND NOT t.tgdeferrable AND NOT t.tginitdeferred
 AND p.oid='hosted_legacy_revision()'::regprocedure
 AND p.pronamespace=(SELECT relnamespace FROM pg_class WHERE oid='sessions'::regclass)
 AND NOT p.prosecdef AND p.proconfig IS NULL AND p.prosrc=$1 AND p.provolatile='v'
 AND l.lanname='plpgsql'
) AND EXISTS(
 SELECT 1 FROM pg_proc p JOIN pg_language l ON l.oid=p.prolang
 WHERE p.oid='hosted_legacy_alias(text)'::regprocedure AND NOT p.prosecdef
 AND p.proconfig IS NULL AND p.prosrc=$2 AND p.provolatile='i' AND p.proisstrict
 AND l.lanname='sql'
)`, hostedLegacyRevisionBody, hostedLegacyAliasBody).Scan(&revisionTrigger); err != nil {
		return nil, err
	}
	if !revisionTrigger {
		return nil, errors.New("hosted identity revision protection is missing or altered; owner must reprovision the schema")
	}
	core, err := NewRawProjectionStore(ctx, pg, RawProjectionOptions{Tenant: tenant})
	if err != nil {
		return nil, err
	}
	cockroach, encoding, err := pgEngine(ctx, pg)
	if err != nil {
		return nil, err
	}
	h := &HostedStore{physical: &Store{pg: pg, ownedDB: pg, hostedRelations: true, cockroach: cockroach, serverEncoding: encoding}, core: core, tenant: tenant, cursor: &hostedCursorState{}}
	core.curationGuard = h.guardCurationIdentity
	core.seatPatterns = h.physical.frictionSeatPatternsSlice
	if _, err = rand.Read(h.cursor.key[:]); err != nil {
		return nil, err
	}
	return h, nil
}
func (h *HostedStore) DB() *sql.DB  { return h.physical.DB() }
func (h *HostedStore) Close() error { return h.physical.Close() }

func (h *HostedStore) MemoryBackendName() string { return h.physical.MemoryBackendName() }
func (h *HostedStore) SetCustomPricing(p map[string]config.CustomModelRate) {
	h.physical.SetCustomPricing(p)
}

func (h *HostedStore) InsightGenerationAvailable() bool {
	return h.physical.InsightGenerationAvailable()
}

func (h *HostedStore) DetectInsightGenerationAvailability(ctx context.Context) error {
	return h.physical.DetectInsightGenerationAvailability(ctx)
}

func (h *HostedStore) revision(ctx context.Context) (hostedRevision, error) {
	var r hostedRevision
	err := h.physical.pg.QueryRowContext(ctx, `SELECT identity_revision,selection_revision,corpus_revision FROM raw_corpus_state WHERE singleton=1`).Scan(&r.Identity, &r.Selection, &r.Corpus)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return r, err
}

// Published rows, aliases and related data share one read-operation snapshot. A view
// borrows the transaction and shared runtime state; it cannot close the pool.
func hostedRead[T any](ctx context.Context, h *HostedStore, read func(*HostedStore, hostedRevision) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if h.readTx != nil {
		value, err := read(h, h.readRevision)
		if err != nil {
			return zero, err
		}
		return value, nil
	}
	tx, err := h.physical.beginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return zero, err
	}
	defer func() { _ = tx.Rollback() }()
	view := &HostedStore{
		physical: h.physical.readView(tx), tenant: h.tenant, cursor: h.cursor,
		core:   &RawProjectionStore{readTx: tx, options: h.core.options},
		readTx: tx, owner: h,
	}
	view.readRevision, err = view.revision(ctx)
	if err != nil {
		return zero, err
	}
	value, err := read(view, view.readRevision)
	if err != nil {
		return zero, err
	}
	if err = tx.Commit(); err != nil {
		return zero, err
	}
	return value, nil
}

// Read failures are also revision checked: a disappearing physical row during
// convergence must retry resolution, not report an accidental not-found result.
func hostedReadWithScope[T any](ctx context.Context, h *HostedStore, scope hostedReadScope, read func(*HostedStore, hostedRevision) (T, error)) (T, error) {
	if scope == hostedPublishedRead {
		return hostedRead(ctx, h, read)
	}
	// Source probes must observe live selection changes, even when called from
	// a published view. Comparing two reads of its snapshot would be vacuous.
	if h.owner != nil {
		h = h.owner
	}
	var zero T
	for range 3 {
		before, err := h.revision(ctx)
		if err != nil {
			return zero, err
		}
		value, readErr := read(h, before)
		after, err := h.revision(ctx)
		if err != nil {
			return zero, err
		}
		if before == after {
			return value, readErr
		}
	}
	return zero, ErrHostedIdentityChanged
}

func (h *HostedStore) SetCursorSecret(secret []byte) {
	h.cursor.mu.Lock()
	h.cursor.key = sha256.Sum256(secret)
	h.cursor.mu.Unlock()
	h.physical.SetCursorSecret(secret)
}

func (h *HostedStore) cipher() (cipher.AEAD, error) {
	h.cursor.mu.RLock()
	key := h.cursor.key
	h.cursor.mu.RUnlock()
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (h *HostedStore) sealCursor(payload string, r hostedRevision) (string, error) {
	if payload == "" {
		return "", nil
	}
	c, err := h.cipher()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, c.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return "", err
	}
	// Pending selection does not change the published identities being paged.
	aad := fmt.Sprintf("hosted-v1:%s:%d", h.tenant, r.Identity)
	return base64.RawURLEncoding.EncodeToString(c.Seal(append([]byte{1}, nonce...), nonce, []byte(payload), []byte(aad))), nil
}

func (h *HostedStore) openCursor(token string, r hostedRevision) (string, error) {
	if token == "" {
		return "", nil
	}
	if len(token) > 32768 {
		return "", ErrHostedCursor
	}
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", ErrHostedCursor
	}
	c, err := h.cipher()
	if err != nil {
		return "", err
	}
	if len(b) < 1+c.NonceSize()+c.Overhead() || b[0] != 1 {
		return "", ErrHostedCursor
	}
	aad := fmt.Sprintf("hosted-v1:%s:%d", h.tenant, r.Identity)
	p, err := c.Open(nil, b[1:1+c.NonceSize()], b[1+c.NonceSize():], []byte(aad))
	if err != nil {
		return "", ErrHostedCursor
	}
	return string(p), nil
}

// Public cursor helpers accept public coordinates only; physical cursor work
// stays inside ListSessions/GetSidebarSessionIndex.
func (h *HostedStore) EncodeCursor(c db.SessionCursor) (string, error) {
	return hostedRead(context.Background(), h, func(h *HostedStore, r hostedRevision) (string, error) {
		id, err := h.resolve(context.Background(), c.ID)
		if err != nil {
			return "", err
		}
		if id.SessionID == "" {
			return "", ErrHostedCursor
		}
		physical := c
		physical.ID = id.SessionID
		cursor, err := h.physical.EncodeCursor(physical)
		if err != nil {
			return "", err
		}
		return h.sealCursor(cursor, r)
	})
}

func (h *HostedStore) DecodeCursor(token string) (db.SessionCursor, error) {
	return hostedRead(context.Background(), h, func(h *HostedStore, r hostedRevision) (db.SessionCursor, error) {
		p, err := h.openCursor(token, r)
		if err != nil {
			return db.SessionCursor{}, err
		}
		c, err := h.physical.DecodeCursor(p)
		if err != nil {
			return c, err
		}
		refs := hostedRefs{}
		refs.add(&c.ID)
		err = refs.mapIDs(context.Background(), h)
		return c, err
	})
}

func (h *HostedStore) EncodeActivityReportToken(payload []byte) (string, error) {
	r, err := h.revision(context.Background())
	if err != nil {
		return "", err
	}
	return h.sealCursor(string(payload), r)
}

func (h *HostedStore) DecodeActivityReportToken(token string) ([]byte, error) {
	r, err := h.revision(context.Background())
	if err != nil {
		return nil, err
	}
	p, err := h.openCursor(token, r)
	return []byte(p), err
}

func (h *HostedStore) SetVectorSearcher(searcher db.VectorSearcher) {
	h.physical.SetVectorSearcher(searcher)
}

func (h *HostedStore) SetSemanticUnavailableReason(reason string) {
	h.physical.SetSemanticUnavailableReason(reason)
}
