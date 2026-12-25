package postgres

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"regexp"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/search/lexical"
	"go.kenn.io/kit/search/textmatch"
)

const (
	wordIndex         = "idx_messages_keyword_folded_fts"
	caseOnlyWordIndex = "idx_messages_keyword_fts"
	cjkIndex          = "idx_messages_dialogue_pgroonga"
	dialogueColumn    = "COALESCE(m.dialogue_text, m.content)"
)

// Split punctuation before PostgreSQL parses filenames, email addresses and
// URLs as single tokens. Query forms already come from the shared analyzer.
func wordVector(column string) string {
	// A tsvector is limited to 1 MiB, including positions. Reserve space
	// for positions and alignment even for short words. Larger messages
	// always reach the existing whole-word and phrase checks.
	return "to_tsvector('simple', CASE WHEN octet_length(" + column + ") > 262144 THEN 'oversizekeyworddocument' ELSE regexp_replace(" + column + " COLLATE \"C\", '[^a-zA-Z0-9]+', ' ', 'g') END)"
}

// Keep PGroonga off the literal ILIKE expression. Its default tokenizer
// can otherwise suppress partial Latin matches even in substring mode.
func cjkText(column string) string { return "(" + column + " || '')" }

func groongaSchema(ctx context.Context, pg hostedQuerier) (string, error) {
	var schema string
	err := pg.QueryRowContext(ctx, `SELECT n.nspname FROM pg_extension e
		JOIN pg_namespace n ON n.oid = e.extnamespace
		WHERE e.extname = 'pgroonga' AND has_schema_privilege(n.oid, 'USAGE')`).Scan(&schema)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return quoteIdentifier(schema)
}

func ensureKeywordIndexes(ctx context.Context, pg *sql.DB, schema string) bool {
	version, err := sessionVersionColumnPG(ctx, pg)
	if err == nil && version != "crdb_internal_mvcc_timestamp" {
		err = withServeIndexAdvisoryLockPG(ctx, pg, schema, func(conn *sql.Conn, quoted string) error {
			return createKeywordIndexes(ctx, conn, schema, quoted)
		})
	}
	if err != nil {
		log.Printf("pg schema: keyword index setup failed: %v", err)
	}
	return err == nil
}

func createKeywordIndexes(ctx context.Context, pg *sql.Conn, schema, quoted string) error {
	create := func(name, expr string) error {
		ddl := "CREATE INDEX CONCURRENTLY IF NOT EXISTS " + name + " ON " + quoted + ".messages USING " + expr
		return ensureConcurrentIndexPG(ctx, pg, schema, quoted, name, ddl)
	}
	folds, err := textFolds(ctx, pg)
	if err != nil {
		return err
	}
	const column = "COALESCE(dialogue_text, content)"
	name, text := caseOnlyWordIndex, column
	if folds {
		name = wordIndex
		text = db.NewQueryBuilder(db.PostgresQueryDialect(), 0).FoldText(column)
	}
	if err := create(name, "gin ("+wordVector(text)+") WITH (fastupdate = off)"); err != nil {
		return err
	}
	if folds {
		if _, err := pg.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+quoted+"."+caseOnlyWordIndex); err != nil {
			return err
		}
	}
	if os.Getenv("AGENTSVIEW_PG_CJK") != "1" {
		return nil
	}
	ext, err := groongaSchema(ctx, pg)
	if err != nil {
		return err
	}
	if ext == "" {
		log.Print("pg search: AGENTSVIEW_PG_CJK=1 but PGroonga is unavailable; using literal CJK search")
		return nil
	}
	return create(cjkIndex, "pgroonga ("+cjkText(column)+" "+ext+".pgroonga_text_full_text_search_ops_v2)")
}

// Probe the actual index so a reader can use it after background creation
// and fall back when connected to an older mirror.
func (s *Store) cjkOperator(ctx context.Context, pattern string) (string, error) {
	if s.cockroach || lexical.EnableCharacterPhrase().IndexFor(pattern) != lexical.IndexCJK {
		return "", nil
	}
	ext, err := groongaSchema(ctx, s.pg)
	if err != nil || ext == "" {
		return "", err
	}
	var ready bool
	err = s.pg.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_am a ON a.oid = c.relam
		WHERE i.indrelid = 'messages'::regclass AND i.indisvalid AND a.amname = 'pgroonga'
		AND c.relname = $1)`, cjkIndex).Scan(&ready)
	if err != nil || !ready {
		return "", err
	}
	return " OPERATOR(" + ext + ".&@) ", nil
}

// The server locale may not classify non-ASCII letters as alphanumeric.
// Use the existing Unicode word matcher for those queries.
var nativeWord = regexp.MustCompile(`^[a-zA-Z0-9]+$`)

func (s *Store) wordIndexReady(ctx context.Context, words db.ContentWords) (bool, error) {
	if s.cockroach || s.hostedRelations {
		return false, nil
	}
	name := wordIndex
	if s.caseOnlyText {
		name = caseOnlyWordIndex
	}
	for _, term := range words.Terms {
		for _, part := range term {
			for _, form := range part {
				if !s.caseOnlyText {
					form = textmatch.Fold(form)
				}
				if len(form) >= 2048 || !nativeWord.MatchString(form) {
					return false, nil
				}
			}
		}
	}
	var ready bool
	err := s.pg.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_am a ON a.oid = c.relam
		WHERE i.indrelid = 'messages'::regclass AND i.indisvalid AND a.amname = 'gin'
		AND c.relname = $1) AND NOT row_security_active('messages'::regclass)`, name).Scan(&ready)
	if ready {
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("search.index", "gin"))
	}
	return ready, err
}

func keywordCandidates(b *db.QueryBuilder, column string, words db.ContentWords, all bool) string {
	var clauses []string
	for _, term := range words.Terms {
		var parts []string
		for _, part := range term {
			var forms []string
			for _, form := range part {
				if b.FoldsText() {
					form = textmatch.Fold(form)
				}
				forms = append(forms, "plainto_tsquery('simple', "+b.Add(form)+")")
			}
			parts = append(parts, "("+strings.Join(forms, " || ")+")")
		}
		clauses = append(clauses, "("+strings.Join(parts, " && ")+")")
	}
	op := " || "
	if all {
		op = " && "
	}
	return wordVector(b.FoldText(column)) + " @@ ((" + strings.Join(clauses, op) + ") || 'oversizekeyworddocument'::tsquery)"
}

// Keep the PGroonga lookup outside the session loop. Otherwise a BitmapAnd
// can repeat the same full-text scan for every session in scope.
func keywordSource(ctx context.Context, f db.ContentSearchFilter, op, predicate string) (string, string) {
	if op == "" || !strings.Contains(predicate, op) {
		return "messages", predicate
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("search.index", "pgroonga"))
	// Leave scoped queries and Boolean expressions free to use other indexes.
	if !cjkOperand.MatchString(strings.Trim(f.Pattern, `"`)) || db.ContentSearchHasSessionScope(f, db.PostgresQueryDialect()) {
		return "messages", predicate
	}
	return "(SELECT * FROM messages m WHERE " + predicate + " OFFSET 0)", "TRUE"
}
