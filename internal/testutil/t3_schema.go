package testutil

// T3StateSchema creates the T3 Code state tables a synthetic T3 database
// needs for delegated-run tests.
const T3StateSchema = `
	CREATE TABLE orchestration_v2_projection_subagents (
		subagent_id TEXT PRIMARY KEY, thread_id TEXT, run_id TEXT,
		child_thread_id TEXT, origin TEXT NOT NULL, started_at TEXT);
	CREATE TABLE orchestration_v2_projection_runs (
		run_id TEXT PRIMARY KEY, provider_thread_id TEXT);
	CREATE TABLE orchestration_v2_projection_provider_threads (
		provider_thread_id TEXT PRIMARY KEY, thread_id TEXT, payload_json TEXT NOT NULL)`
