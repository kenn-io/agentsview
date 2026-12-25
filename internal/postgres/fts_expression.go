package postgres

import (
	"regexp"

	"go.kenn.io/agentsview/internal/db"
)

// A mixed operand can begin inside a Latin token. PGroonga's default
// tokenizer may lose that match when the index is used.
var cjkOperand = regexp.MustCompile(`^[\p{Han}\p{Hiragana}\p{Katakana}\p{Hangul}]+$`)

// pgFTSExpression preserves the Boolean structure of prepared FTS queries.
// Only the parsed operands go to PGroonga, never user-supplied query syntax.
func pgFTSExpression(d db.QueryDialect, pattern, column string, pb *paramBuilder, op string) (string, error) {
	expr, err := db.ParseFTSExpression(pattern)
	if err != nil {
		return "", err
	}
	if expr == nil {
		return "FALSE", nil
	}
	return pgFTSSQL(d, expr, column, pb, op), nil
}

func pgFTSSQL(d db.QueryDialect, expr *db.FTSExpr, column string, pb *paramBuilder, op string) string {
	if expr.Op == "term" {
		if op != "" && cjkOperand.MatchString(expr.Term) {
			return cjkText(column) + op + pb.add(expr.Term)
		}
		return textMatch(d, column, pb, escapeLike(expr.Term))
	}
	left := pgFTSSQL(d, expr.Left, column, pb, op)
	right := pgFTSSQL(d, expr.Right, column, pb, op)
	if expr.Op == "NOT" {
		return "(" + left + " AND NOT (" + right + "))"
	}
	return "(" + left + " " + expr.Op + " " + right + ")"
}
