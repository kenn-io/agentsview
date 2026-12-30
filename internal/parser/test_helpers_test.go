package parser

import (
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// Parsed time.Time values used as expected results in
// timestamp parsing tests.
var testJan15_1030UTC = time.Date(
	2024, 1, 15, 10, 30, 0, 0, time.UTC,
)

// --- Data Generators ---

// --- Assertions ---
