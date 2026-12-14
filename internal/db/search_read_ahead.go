package db

import (
	"context"
	"database/sql"
	"slices"
	"sync"
	"time"
)

// Serial tests can override the gate to exercise either path.
var readAheadMinRowCost = 150 * time.Microsecond

// Serial tests install these hooks before starting a search.
var (
	readAheadStarted  func()
	readAheadFinished func(int64)
	readAheadCalled   func()
)

const (
	readAheadSamples = 32
	readAheadRowSQL  = `SELECT m.role, s.deleted_at FROM messages m JOIN sessions s ON s.id = m.session_id WHERE m.id = ?`
)

// readAhead warms message and session pages without affecting search results.
func (db *DB) readAhead(ctx context.Context, q messageRowsQuerier, idsSQL string, args ...any) {
	if readAheadCalled != nil {
		readAheadCalled()
	}
	firstRelease, ok := db.readAheads.tryAcquire(readAheadSlots)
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
	if err != nil || len(ids) <= readAheadSamples {
		return
	}
	var durations [readAheadSamples]time.Duration
	for i := range readAheadSamples {
		start := time.Now()
		err := scanReadAheadRow(q.QueryContext(ctx, readAheadRowSQL, ids[i*len(ids)/readAheadSamples]))
		durations[i] = time.Since(start)
		if err != nil {
			return
		}
	}
	slices.Sort(durations[:])
	if durations[readAheadSamples/2] < readAheadMinRowCost {
		return
	}

	type worker struct {
		conn    *sql.Conn
		release func()
	}
	var workers []worker
	for i := range min(readAheadSlots, len(ids)/readAheadSamples) {
		var release func()
		if i > 0 {
			var ok bool
			release, ok = db.readAheads.tryAcquire(readAheadSlots)
			if !ok {
				break
			}
		}
		conn, err := db.getReader().tryConn(ctx)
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
				if readAheadFinished != nil {
					readAheadFinished(read)
				}
			}()
			stmt, err := w.conn.PrepareContext(ctx, readAheadRowSQL)
			if err != nil {
				return
			}
			defer stmt.Close()
			if readAheadStarted != nil {
				readAheadStarted()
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
		var role string
		var deleted sql.NullString
		if err := rows.Scan(&role, &deleted); err != nil {
			return err
		}
	}
	return rows.Err()
}
