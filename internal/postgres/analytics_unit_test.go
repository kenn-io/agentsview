package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

type analyticsProbeDriver struct{}

type analyticsProbeConn struct {
	state *analyticsProbeState
}

type analyticsProbeRows struct {
	columns []string
	values  [][]driver.Value
	next    int
}

type analyticsProbeState struct {
	mu            sync.Mutex
	extraSessions [][]driver.Value
	queries       []string
	args          [][]any
}

var (
	analyticsProbeRegisterOnce sync.Once
	analyticsProbeStatesMu     sync.Mutex
	analyticsProbeStates       = map[string]*analyticsProbeState{}
)

func newAnalyticsProbeDB(
	t *testing.T, state *analyticsProbeState,
) *sql.DB {
	t.Helper()
	analyticsProbeRegisterOnce.Do(func() {
		sql.Register("agentsview_analytics_probe", analyticsProbeDriver{})
	})
	name := t.Name()
	analyticsProbeStatesMu.Lock()
	analyticsProbeStates[name] = state
	analyticsProbeStatesMu.Unlock()
	t.Cleanup(func() {
		analyticsProbeStatesMu.Lock()
		delete(analyticsProbeStates, name)
		analyticsProbeStatesMu.Unlock()
	})

	pg, err := sql.Open("agentsview_analytics_probe", name)
	require.NoError(t, err, "open analytics probe db")
	t.Cleanup(func() { pg.Close() })
	return pg
}

func (analyticsProbeDriver) Open(name string) (driver.Conn, error) {
	analyticsProbeStatesMu.Lock()
	state := analyticsProbeStates[name]
	analyticsProbeStatesMu.Unlock()
	return &analyticsProbeConn{state: state}, nil
}

func (c *analyticsProbeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not implemented")
}

func (c *analyticsProbeConn) Close() error { return nil }

func (c *analyticsProbeConn) Begin() (driver.Tx, error) {
	return nil, errors.New("begin not implemented")
}

func (c *analyticsProbeConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (c *analyticsProbeConn) QueryContext(
	_ context.Context, query string, args []driver.NamedValue,
) (driver.Rows, error) {
	values := make([]any, len(args))
	for i, arg := range args {
		values[i] = arg.Value
	}
	c.state.mu.Lock()
	c.state.queries = append(c.state.queries, query)
	c.state.args = append(c.state.args, values)
	c.state.mu.Unlock()

	normalized := strings.ToLower(query)
	switch {
	case strings.Contains(normalized, "select distinct model"):
		if len(values) != 2 || values[0] != pgx.QueryExecModeDescribeExec {
			return nil, errors.New("expected model lookup planned for the session array")
		}
		ids, ok := values[1].([]string)
		if !ok {
			return nil, errors.New("expected session IDs")
		}
		sessionModels := make([][]driver.Value, 0, len(ids))
		for _, id := range ids {
			sessionModels = append(sessionModels, []driver.Value{"model-" + id})
		}
		return &analyticsProbeRows{
			columns: []string{"model"},
			values:  sessionModels,
		}, nil
	case strings.Contains(normalized, "from sessions") &&
		strings.Contains(normalized, "message_count, agent, project"):
		return &analyticsProbeRows{
			columns: []string{
				"id", "date", "message_count", "agent", "project",
				"total_output_tokens", "has_total_output_tokens",
			},
			values: append([][]driver.Value{
				{
					"s1", time.Date(2024, 6, 3, 9, 0, 0, 0, time.UTC),
					int64(10), "claude", "alpha", int64(0), false,
				},
				{
					"s2", time.Date(2024, 6, 4, 9, 0, 0, 0, time.UTC),
					int64(20), "codex", "beta", int64(0), false,
				},
			}, c.state.extraSessions...),
		}, nil
	case strings.Contains(normalized, "from messages"):
		if strings.Contains(normalized, "to_char") {
			return nil, errors.New("velocity query must scan native timestamps")
		}
		return &analyticsProbeRows{
			columns: []string{
				"session_id", "ordinal", "role",
				"timestamp", "content_length",
			},
			values: [][]driver.Value{
				{
					"s1", int64(0), "user",
					time.Date(2024, 6, 3, 9, 0, 0, 0, time.UTC),
					int64(2),
				},
				{
					"s1", int64(1), "assistant",
					time.Date(2024, 6, 3, 9, 0, 10, 0, time.UTC),
					int64(5),
				},
			},
		}, nil
	default:
		return nil, errors.New("unexpected analytics query")
	}
}

func (r *analyticsProbeRows) Columns() []string { return r.columns }

func (r *analyticsProbeRows) Close() error { return nil }

func (r *analyticsProbeRows) Next(dest []driver.Value) error {
	if r.next >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.next])
	r.next++
	return nil
}

func TestQueryVelocityMsgsScansNativeTimestamps(t *testing.T) {
	store := &Store{
		pg: newAnalyticsProbeDB(t, &analyticsProbeState{}),
	}
	sessionMsgs := map[string][]velocityMsg{}

	err := store.queryVelocityMsgs(
		t.Context(),
		[]string{"s1"},
		time.UTC,
		sessionMsgs,
	)
	require.NoError(t, err, "queryVelocityMsgs")

	require.Len(t, sessionMsgs["s1"], 2)
	assert.Equal(t, "assistant", sessionMsgs["s1"][1].role)
	assert.True(t, sessionMsgs["s1"][1].valid)
	assert.InDelta(t, 10.0,
		sessionMsgs["s1"][1].ts.Sub(sessionMsgs["s1"][0].ts).Seconds(), 1e-9)
}

func TestGetAnalyticsSummaryModelsFollowFilteredSessions(t *testing.T) {
	t.Parallel()
	state := &analyticsProbeState{}
	want := []string{"model-s1"}
	for i := range maxPGVars {
		id := fmt.Sprintf("x%03d", i)
		state.extraSessions = append(state.extraSessions, []driver.Value{
			id, time.Date(2024, 6, 3, 9, 0, 0, 0, time.UTC),
			int64(1), "claude", "alpha", int64(0), false,
		})
		want = append(want, "model-"+id)
	}
	store := &Store{pg: newAnalyticsProbeDB(t, state)}

	resp, err := store.GetAnalyticsSummary(
		t.Context(),
		db.AnalyticsFilter{
			From:     "2024-06-03",
			To:       "2024-06-03",
			Timezone: "UTC",
		},
	)
	require.NoError(t, err, "GetAnalyticsSummary")
	assert.Equal(t, want, resp.Models)
	assert.Equal(t, 1, strings.Count(strings.Join(state.queries, "\n"), "SELECT DISTINCT model"))
}

func TestGetAnalyticsSummaryConcentration(t *testing.T) {
	t.Parallel()
	store := &Store{pg: newAnalyticsProbeDB(t, &analyticsProbeState{})}
	resp, err := store.GetAnalyticsSummary(t.Context(), db.AnalyticsFilter{
		From: "2024-06-03", To: "2024-06-04", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, "beta", resp.MostActive)
	assert.InDelta(t, 0.667, resp.Concentration, 0)
}
