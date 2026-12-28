package db

import (
	"strings"
	"time"
)

// BuildAnalyticsWhere shares filter decisions; callers append their date and time predicates in query order.
func BuildAnalyticsWhere(f AnalyticsFilter, b *QueryBuilder, prefix, sessionID string, datePreds []string) string {
	if sessionID == "" {
		sessionID = prefix + "id"
	}
	q := func(col string) string {
		if col == "id" {
			return sessionID
		}
		return prefix + col
	}
	preds := append([]string{q("message_count") + " > 0", RelationshipExclusionSQL(f.IncludeSubagents, f.IncludeForks, prefix), q("deleted_at") + " IS NULL"}, datePreds...)
	if values := CSVFilterValues(f.Machine); len(values) > 0 {
		preds = append(preds, b.MachinePredicate(sessionID, q("machine"), values))
	}
	if pred := b.ProjectPredicate(q("project"), f.Project, true); pred != "" {
		preds = append(preds, pred)
	}
	if pred := b.ProjectPredicate(q("project"), f.ExcludeProject, false); pred != "" {
		preds = append(preds, pred)
	}
	if f.GitBranch != "" {
		preds = append(preds, BranchPairPredicate(q("project"), q("git_branch"), f.GitBranch, func(v string) string { return b.Add(v) }))
	}
	if values := CSVFilterValues(f.Agent); len(values) > 0 {
		preds = append(preds, inPredicate(q("agent"), values, b))
	}
	if values := CSVFilterValues(f.Model); len(values) > 0 {
		pred := inPredicate("m.model", values, b)
		if b.Dialect.messageMembership != nil {
			preds = append(preds, b.Dialect.messageMembership(sessionID, pred))
		} else {
			preds = append(preds, "EXISTS (SELECT 1 FROM messages m WHERE m.session_id = "+sessionID+" AND "+pred+")")
		}
	}
	if f.MinUserMessages > 0 {
		preds = append(preds, q("user_message_count")+" >= "+b.Add(f.MinUserMessages))
	}
	scope := NormalizeAutomatedScope(f.AutomatedScope, f.ExcludeAutomated)
	if f.ExcludeOneShot {
		pred := q("user_message_count") + " > 1"
		if scope != "human" {
			pred = "(" + pred + " OR " + q("is_automated") + " = " + b.Dialect.TrueLiteral() + ")"
		}
		pred = f.oneShotExclusionSQL(pred, prefix)
		preds = append(preds, pred)
	}
	if pred := b.Dialect.AutomatedScopePredicate(scope, q("is_automated")); pred != "" {
		preds = append(preds, pred)
	}
	if f.ExcludeInteractive {
		preds = append(preds, q("is_automated")+" = "+b.Dialect.TrueLiteral())
	}
	if f.ActiveSince != "" {
		preds = append(preds, b.activitySincePredicate(prefix, f.ActiveSince))
	}
	if pred := b.reportTerminationPredicate(f.Termination, prefix); pred != "" {
		preds = append(preds, pred)
	}
	return strings.Join(preds, " AND ")
}

func (b *QueryBuilder) activitySincePredicate(prefix, cutoff string) string {
	if t, err := time.Parse(time.RFC3339Nano, cutoff); err == nil {
		cutoff = t.UTC().Format(time.RFC3339Nano)
	}
	param := b.Dialect.activityParam(b.Add(cutoff))
	return b.Dialect.Instant(b.activityExpr(prefix)) + " >= " + b.Dialect.Instant(param)
}

func (b *QueryBuilder) activityExpr(prefix string) string {
	return "COALESCE(" + b.Dialect.timestampExpr(prefix+"ended_at") + ", " + b.Dialect.timestampExpr(prefix+"started_at") + ", " + prefix + "created_at)"
}

func (b *QueryBuilder) reportTerminationPredicate(status, prefix string) string {
	activity := b.activityExpr(prefix)
	if b.Dialect.terminationKind == timestampUnixSeconds {
		activity = "CAST(strftime('%s', " + activity + ") AS INTEGER)"
	}
	return renderTerminationPredicate(status, prefix+"termination_status", func(cutoff time.Time) string {
		return activity + " > " + b.terminationParam(cutoff)
	})
}
