//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/storage"
)

func TestSetAsideDefersVectorsAcrossPushPaths(t *testing.T) {
	s, local, pg := newVectorPushTestSync(t)
	seedVectorSession(t, local, "held")
	seedVectorSession(t, local, "healthy")
	source := &fakeVectorSource{
		gen:    storage.VectorGenerationInfo{Fingerprint: "held-vectors", Model: "m", Dimension: 4},
		hasGen: true,
		hashes: map[string]string{"held": "old", "healthy": "healthy"},
		docs: map[string][]storage.VectorPushDoc{
			"held":    {vdoc("held", "held#0", 0, "old", "old", []float32{1, 0, 0, 0})},
			"healthy": {vdoc("healthy", "healthy#0", 0, "healthy", "healthy", []float32{0, 1, 0, 0})},
		},
	}
	s.vectorSource = source
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	_, err = pg.ExecContext(t.Context(), `CREATE FUNCTION refuse_held() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.id = 'held' THEN RAISE EXCEPTION 'refused'; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_held BEFORE INSERT OR UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse_held()`)
	require.NoError(t, err)
	name := "changed"
	require.NoError(t, local.RefreshSessionName(t.Context(), "held", &name))
	source.hashes["held"] = "new"
	source.docs["held"] = []storage.VectorPushDoc{vdoc("held", "held#0", 0, "new", "new", []float32{0, 0, 1, 0})}
	for i := 0; i < setAsideLimit; i++ {
		result, err := s.Push(t.Context(), false, nil)
		require.NoError(t, err)
		require.Equal(t, 1, result.Errors)
	}
	checkHeld := func() {
		t.Helper()
		var content string
		require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT content FROM vector_documents WHERE doc_key = 'held#0'`).Scan(&content))
		require.Equal(t, "old", content)
	}
	result, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, result.SessionsPushed)
	require.Contains(t, result.Vectors.DeferredSessionIDs, "held")
	checkHeld()

	require.NoError(t, local.RefreshSessionName(t.Context(), "healthy", &name))
	result, err = s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.SessionsPushed)
	require.Contains(t, result.Vectors.DeferredSessionIDs, "held")
	checkHeld()

	_, err = pg.ExecContext(t.Context(), `DROP TRIGGER refuse_held ON sessions`)
	require.NoError(t, err)
	name = "retried"
	require.NoError(t, local.RefreshSessionName(t.Context(), "held", &name))
	result, err = s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	var content string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT content FROM vector_documents WHERE doc_key = 'held#0'`).Scan(&content))
	require.Equal(t, "new", content)
}
