package db

import (
	"context"
	"database/sql"
	"slices"
	"sync"
	"time"
)

// Serial tests can override the gate to exercise either path.
var (
	ReadAheadMinRowCost = 150 * time.Microsecond
	ReadAheadSamples    = 32
)

// Serial tests install these hooks before starting a search.
var (
	ReadAheadStarted  func()
	ReadAheadFinished func(int64)
)

const readAheadRowSQL = `SELECT m.role, s.deleted_at FROM messages m JOIN sessions s ON s.id = m.session_id WHERE m.id = ?`

// ReadAhead warms message and session pages without affecting search results.
func (db *DB) ReadAhead(ctx context.Context, q MessageRowsQuerier, idsSQL string, args ...any) {
	db.ReadAheadRows(ctx, q, readAheadRowSQL, idsSQL, args...)
}

func (db *DB) ReadAheadRows(ctx context.Context, q MessageRowsQuerier, rowSQL, idsSQL string, args ...any) {
	firstRelease, ok := db.ReadAheads.TryAcquire(ReadAheadSlots)
	if !ok {
		return
	}
	defer firstRelease()
	ids, err := func() ([]int64, error) {
		rows, err := q.QueryContext(ctx, idsSQL, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return ids, rows.Err()
	}()
	samples := ReadAheadSamples
	if err != nil || len(ids) <= samples {
		return
	}
	durations := make([]time.Duration, samples)
	for i := range samples {
		start := time.Now()
		err := scanReadAheadRow(q.QueryContext(ctx, rowSQL, ids[i*len(ids)/samples]))
		durations[i] = time.Since(start)
		if err != nil {
			return
		}
	}
	slices.Sort(durations)
	if durations[samples/2] < ReadAheadMinRowCost {
		return
	}

	type worker struct {
		conn    *sql.Conn
		release func()
	}
	var workers []worker
	for i := range min(ReadAheadSlots, len(ids)/samples) {
		var release func()
		if i > 0 {
			var ok bool
			release, ok = db.ReadAheads.TryAcquire(ReadAheadSlots)
			if !ok {
				break
			}
		}
		conn, err := db.Reader().tryConn(ctx)
		if err != nil || conn == nil {
			if release != nil {
				release()
			}
			break
		}
		workers = append(workers, worker{conn, release})
	}
	var wg sync.WaitGroup
	for i, w := range workers {
		wg.Go(func() {
			if w.release != nil {
				defer w.release()
			}
			defer w.conn.Close()
			var read int64
			defer func() {
				if ReadAheadFinished != nil {
					ReadAheadFinished(read)
				}
			}()
			stmt, err := w.conn.PrepareContext(ctx, rowSQL)
			if err != nil {
				return
			}
			defer stmt.Close()
			if ReadAheadStarted != nil {
				ReadAheadStarted()
			}
			for j := i; j < len(ids); j += len(workers) {
				if ctx.Err() != nil || db.readPause.Load() != nil {
					return
				}
				if err := scanReadAheadRow(stmt.QueryContext(ctx, ids[j])); err != nil {
					return
				}
				read++
			}
		})
	}
	wg.Wait()
}

func scanReadAheadRow(rows *sql.Rows, err error) error {
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}
