package coretest

import (
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

type FilterMatrixDialect struct {
	Name                        string
	Dialect                     db.QueryDialect
	TrueSQL, FalseSQL, Activity string
}

var FilterMatrixDialects = []FilterMatrixDialect{
	{"sqlite", db.SQLiteQueryDialect(), "1", "0", db.SQLiteInstant("COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, ''), s.created_at)") + " >= " + db.SQLiteInstant("?")},
	{"postgres", db.PostgresQueryDialect(), "TRUE", "FALSE", "COALESCE(s.ended_at, s.started_at, s.created_at) >= ?::timestamptz"},
	{"clickhouse", db.ClickHouseQueryDialect(), "true", "false", "COALESCE(s.ended_at, s.started_at, s.created_at) >= parseDateTime64BestEffort(?, 6, 'UTC')"},
}

func MatrixSQL(d FilterMatrixDialect, sql string, offset int) string {
	if d.Name != "postgres" {
		return sql
	}
	for strings.Contains(sql, "?") {
		offset++
		sql = strings.Replace(sql, "?", fmt.Sprintf("$%d", offset), 1)
	}
	return sql
}
