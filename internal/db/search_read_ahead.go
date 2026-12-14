package db

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

// Serial tests can override the gate to exercise either path.
var readAheadMinRowCost = 150 * time.Microsecond

const (
	readAheadSamples = 32
	readAheadRowSQL  = `SELECT m.role, s.deleted_at FROM messages m JOIN sessions s ON s.id = m.session_id WHERE m.id = ?`
)

// readAhead warms message and session pages without affecting search results.
func (db *DB) readAhead(ctx context.Context, q messageRowsQuerier, idsSQL string, args ...any) {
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
	start := time.Now()
	for i := range readAheadSamples {
		err := func() error {
			rows, err := q.QueryContext(ctx, readAheadRowSQL, ids[i*len(ids)/readAheadSamples])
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
		}()
		if err != nil {
			return
		}
	}
	if time.Since(start)/readAheadSamples < readAheadMinRowCost {
		return
	}

	type worker struct {
		conn    *sql.Conn
		release func()
	}
	var workers []worker
	for range readAheadSlots {
		release, ok := db.readAheads.tryAcquire(readAheadSlots)
		if !ok {
			break
		}
		conn, err := db.getReader().tryConn(ctx)
		if err != nil || conn == nil {
			release()
			break
		}
		workers = append(workers, worker{conn, release})
	}
	var wg sync.WaitGroup
	for i, w := range workers {
		wg.Go(func() {
			defer w.release()
			defer w.conn.Close()
			var read int64
			defer func() { db.readAheadRows.Add(read) }()
			stmt, err := w.conn.PrepareContext(ctx, readAheadRowSQL)
			if err != nil {
				return
			}
			defer stmt.Close()
			if db.readAheadStarted != nil {
				db.readAheadStarted()
			}
			for j := i; j < len(ids); j += len(workers) {
				if ctx.Err() != nil || db.readPause.Load() != nil {
					return
				}
				var role string
				var deleted sql.NullString
				if err := stmt.QueryRowContext(ctx, ids[j]).Scan(&role, &deleted); err != nil {
					return
				}
				read++
			}
		})
	}
	wg.Wait()
}
