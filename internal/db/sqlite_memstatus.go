//go:build cgo

package db

/*
int sqlite3_config(int, ...);
long long sqlite3_memory_used(void);

// SQLITE_CONFIG_MEMSTATUS from sqlite3.h.
#define AGENTSVIEW_SQLITE_CONFIG_MEMSTATUS 9

// cgo cannot call a variadic C function, so this wraps the one call.
static int agentsviewDisableSQLiteMemoryStatistics(void) {
	return sqlite3_config(AGENTSVIEW_SQLITE_CONFIG_MEMSTATUS, 0);
}
*/
import "C"

import "fmt"

// SQLite counts every allocation by default, and it guards the counters with
// one mutex for the whole process. Connections that work at the same time,
// such as the serving readers beside the writer or parallel tests, then queue
// on that mutex for each allocation. Nothing here reads the counters, so turn
// them off. SQLite accepts the setting only before it initializes, which
// happens on the first open, so this runs at package initialization.
func init() {
	if rc := C.agentsviewDisableSQLiteMemoryStatistics(); rc != 0 {
		panic(fmt.Sprintf(
			"turning off SQLite memory statistics: sqlite3_config returned %d; "+
				"SQLite must not be opened before package db initializes",
			int(rc),
		))
	}
}

// sqliteMemoryUsed reports the bytes SQLite has allocated. It stays zero
// while memory statistics are off.
func sqliteMemoryUsed() int64 {
	return int64(C.sqlite3_memory_used())
}
