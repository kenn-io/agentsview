package postgres

import (
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/search/lexical"
)

// pgFTSExpression preserves the Boolean structure of prepared FTS queries.
// Only the parsed operands go to PGroonga, never user-supplied query syntax.
func pgFTSExpression(pattern, column string, pb *paramBuilder, op string) (string, error) {
	expr, err := db.ParseFTSExpression(pattern)
	if err != nil {
		return "", err
	}
	if expr == nil {
		return "FALSE", nil
	}
	return pgFTSSQL(expr, column, pb, op), nil
}

func pgFTSSQL(expr *db.FTSExpr, column string, pb *paramBuilder, op string) string {
	if expr.Op == "term" {
		if op != "" && lexical.EnableCharacterPhrase().IndexFor(expr.Term) == lexical.IndexCJK {
			return cjkText(column) + op + pb.add(expr.Term)
		}
		return column + " ILIKE '%'||" + pb.add(escapeLike(expr.Term)) + "||'%' ESCAPE E'\\\\'"
	}
	left := pgFTSSQL(expr.Left, column, pb, op)
	right := pgFTSSQL(expr.Right, column, pb, op)
	if expr.Op == "NOT" {
		return "(" + left + " AND NOT (" + right + "))"
	}
	return "(" + left + " " + expr.Op + " " + right + ")"
}
