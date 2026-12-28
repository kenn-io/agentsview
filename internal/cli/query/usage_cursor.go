package query

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/cursorusage"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/timeutil"
)

var (
	newCursorUsageClient = cursorusage.NewClient
	cursorUsageNow       = time.Now
)

type UsageCursorConfig struct {
	Since         string
	Until         string
	All           bool
	PageSize      int
	Email         string
	UserID        string
	EmailChanged  bool
	UserIDChanged bool
}

func NewUsageCursorCommand() *cobra.Command {
	var cfg UsageCursorConfig
	cmd := &cobra.Command{
		Use:   "cursor",
		Short: "Ingest Cursor admin usage events",
		Long: "Fetch Cursor organization usage through the configured admin API and store it in the local archive. " +
			"It requires a Cursor admin API key. " +
			"Explicit --email or --user-id overrides the configured member selection. " +
			"A blank --email \"\" or --user-id \"\" clears both configured member filters and fetches the whole organization, unless the other flag names a member.",
		Example:      "  agentsview source cursor sync-usage --since 2026-10-01 --until 2026-10-07",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cli.RejectBlankFilters(cmd, "since", "until"); err != nil {
				return err
			}
			for _, f := range []struct{ flag, value string }{{"since", cfg.Since}, {"until", cfg.Until}} {
				if value := strings.TrimSpace(f.value); value != "" && !timeutil.IsValidDate(value) {
					return cli.ValidationError(fmt.Errorf("invalid --%s %q", f.flag, f.value), "use a valid calendar date as YYYY-MM-DD")
				}
			}
			cfg.EmailChanged = cmd.Flags().Changed("email")
			cfg.UserIDChanged = cmd.Flags().Changed("user-id")
			return runUsageCursor(cmd.Context(), cfg)
		},
	}
	cmd.Flags().StringVar(&cfg.Since, "since", "", "Start date (YYYY-MM-DD)")
	cmd.Flags().StringVar(&cfg.Until, "until", "", "End date (YYYY-MM-DD)")
	cmd.Flags().BoolVar(&cfg.All, "all", false, "Include all history")
	cmd.Flags().IntVar(&cfg.PageSize, "page-size", 100, "Events per request page")
	cmd.Flags().StringVar(&cfg.Email, "email", "", "Filter by user email")
	cmd.Flags().StringVar(&cfg.UserID, "user-id", "", "Filter by user ID")
	return cmd
}

func runUsageCursor(ctx context.Context, cfg UsageCursorConfig) error {
	appCfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		return err
	}
	database, writeLock, err := daemonctl.OpenWriteDB(
		ctx,
		appCfg,
	)
	if err != nil {
		return err
	}
	defer daemonctl.CloseWriteDB(database, writeLock)

	apiKey, err := appCfg.ResolveCursorAdminAPIKey()
	if err != nil {
		return err
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return errors.New("missing Cursor admin API key")
	}

	email := strings.TrimSpace(cfg.Email)
	userID := strings.TrimSpace(cfg.UserID)
	if !cfg.EmailChanged && !cfg.UserIDChanged {
		email = strings.TrimSpace(appCfg.CursorAdminEmail)
		userID = strings.TrimSpace(appCfg.CursorAdminUserID)
	} else {
		if !cfg.EmailChanged {
			email = ""
		}
		if !cfg.UserIDChanged {
			userID = ""
		}
	}

	loc := timeutil.LocalLocation()

	start, end, err := ResolveCursorUsageWindow(cfg, loc)
	if err != nil {
		return err
	}

	pendingKey := ""
	var pendingCutoff time.Time
	if email == "" && userID == "" {
		selection := "since=" + strings.TrimSpace(cfg.Since) + ",until=" + strings.TrimSpace(cfg.Until)
		if cfg.All {
			selection = "all"
		}
		pendingKey = usagedb.CursorAttributionPendingPrefix + selection
		pending, err := database.GetSyncState(ctx, pendingKey)
		if err != nil {
			return err
		}
		parts := strings.Split(pending, ",")
		if len(parts) == 3 {
			pendingStart, startErr := time.Parse(time.RFC3339Nano, parts[0])
			pendingEnd, endErr := time.Parse(time.RFC3339Nano, parts[1])
			cutoff, cutoffErr := time.Parse(time.RFC3339Nano, parts[2])
			if startErr == nil && endErr == nil && cutoffErr == nil {
				start, end, pendingCutoff = pendingStart, pendingEnd, cutoff
			}
		}
	}

	pageSize := cfg.PageSize
	if pageSize <= 0 {
		pageSize = 100
	}

	client := newCursorUsageClient(apiKey)
	client.OnRetry = func(page int, err error, wait time.Duration) {
		fmt.Fprintf(os.Stderr, "Cursor usage page %d: %v; retrying in %s\n",
			page, err, wait.Round(time.Second))
	}
	closedThrough := cursorUsageNow().UTC().Truncate(time.Hour)
	events, err := client.FetchAllUsageEvents(ctx, cursorusage.Query{
		StartDate: start,
		EndDate:   end,
		PageSize:  pageSize,
		Email:     email,
		UserID:    userID,
	})
	if err != nil {
		return err
	}

	polledAt := time.Now().UTC()
	rows := make([]db.CursorUsageEvent, 0, len(events))
	fetched := make(map[string]map[string]bool, len(events))
	for _, ev := range events {
		row := cursorUsageRow(ev)
		rows = append(rows, row)
		key := db.CursorUsageEventDedupKey(row)
		if fetched[key] == nil {
			fetched[key] = make(map[string]bool)
		}
		fetched[key][row.ConversationID] = true
	}
	if err := database.InsertCursorUsageEvents(ctx, rows); err != nil {
		return err
	}
	var attributionErr error
	if email == "" && userID == "" {
		if database.NeedsResync() {
			fmt.Fprintf(os.Stdout, "Imported %d events; skipped account reporting until the archive rebuild finishes. Rerun this sync then.\n", len(rows))
			return nil
		}
		if pendingCutoff.After(closedThrough) {
			attributionErr = errors.New("saved the events, but Cursor account attribution is waiting for the clock to reach the last sync time")
			goto imported
		}
		windowEnd := end.Add(time.Millisecond)
		if windowEnd.After(closedThrough) {
			windowEnd = closedThrough
		}
		if start.Before(windowEnd) {
			storedCounts := make(map[string]int, len(fetched))
			for key, conversations := range fetched {
				stored, err := database.CursorUsageConversations(ctx, key)
				if err != nil {
					return err
				}
				storedCounts[key] = len(stored)
				if conversations[""] && len(conversations) == 1 {
					delete(conversations, "")
					if len(stored) == 1 {
						conversations[stored[0]] = true
					}
				}
			}
			if windowEnd.After(pendingCutoff) {
				pendingCutoff = windowEnd
			}
			pending := start.UTC().Format(time.RFC3339Nano) + "," + end.UTC().Format(time.RFC3339Nano) + "," + pendingCutoff.UTC().Format(time.RFC3339Nano)
			if err := database.SetSyncState(ctx, pendingKey, pending); err != nil {
				return err
			}
			const rosterWindow = 30 * 24 * time.Hour
			windows := map[int64]bool{}
			priorHours, err := database.CursorAccountHours(ctx, start, windowEnd)
			if err != nil {
				return err
			}
			for _, hour := range priorHours {
				windows[int64(hour.Start.Sub(start)/rosterWindow)] = true
			}
			for _, ev := range events {
				hour := ev.Timestamp.UTC().Truncate(time.Hour)
				if !hour.Before(start) && !hour.Add(time.Hour).After(windowEnd) {
					windows[int64(ev.Timestamp.Sub(start)/rosterWindow)] = true
				}
			}
			var users []string
			seenUsers := map[string]bool{}
			membersByWindow := map[int64]map[string]bool{}
			type memberWindow struct{ start, end time.Time }
			userWindows := map[string][]memberWindow{}
			for from, index := start, int64(0); from.Before(windowEnd); index++ {
				to := from.Add(rosterWindow)
				if to.After(windowEnd) {
					to = windowEnd
				}
				if windows[index] {
					members, err := client.ListDailyUsageUsers(ctx, from, to)
					if err != nil {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						attributionErr = fmt.Errorf("saved the events, but Cursor account attribution for %s to %s failed requesting the team roster: %v", start.In(loc).Format("2006-01-02"), end.In(loc).Format("2006-01-02"), err) //nolint:errorlint // Keep the attribution context in CLI diagnostics.
						goto imported
					}
					membersByWindow[index] = map[string]bool{}
					for _, id := range members {
						if membersByWindow[index][id] {
							continue
						}
						membersByWindow[index][id] = true
						userWindows[id] = append(userWindows[id], memberWindow{from, to})
						if !seenUsers[id] {
							users = append(users, id)
							seenUsers[id] = true
						}
					}
				}
				from = to
			}
			owners := map[string]string{}
			keyHours := map[string]time.Time{}
			ambiguous := map[usagedb.CursorAccountHour]bool{}
			for _, id := range users {
				for _, window := range userWindows[id] {
					memberEvents, err := client.FetchAllUsageEvents(ctx, cursorusage.Query{StartDate: window.start, EndDate: window.end.Add(-time.Millisecond), PageSize: 1000, UserID: id})
					if err != nil {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						attributionErr = fmt.Errorf("saved the events, but Cursor account attribution for %s to %s failed requesting usage for member %s: %v", start.In(loc).Format("2006-01-02"), end.In(loc).Format("2006-01-02"), id, err) //nolint:errorlint // Keep the attribution context in CLI diagnostics.
						goto imported
					}
					for _, ev := range memberEvents {
						row := cursorUsageRow(ev)
						hour := ev.Timestamp.UTC().Truncate(time.Hour)
						if hour.Before(start) || hour.Add(time.Hour).After(windowEnd) {
							continue
						}
						key := db.CursorUsageEventDedupKey(row)
						if cursorAccountUnresolved(id, hour, row.ConversationID, storedCounts[key], fetched[key], ambiguous) {
							continue
						}
						for conversation := range fetched[key] {
							// Insertion claims the unnamed row for a named conversation.
							if conversation == "" && len(fetched[key]) > 1 {
								continue
							}
							matchKey := key
							if conversation != "" {
								matchKey += ":" + conversation
							}
							if !cursorUsageMemberMatches(fetched[key], conversation, row.ConversationID) {
								continue
							}
							keyHours[matchKey] = hour
							if previous, ok := owners[matchKey]; ok && previous != id {
								if previous != "" {
									ambiguous[usagedb.CursorAccountHour{UserID: previous, Start: hour}] = true
								}
								ambiguous[usagedb.CursorAccountHour{UserID: id, Start: hour}] = true
								owners[matchKey] = ""
							} else if !ok {
								owners[matchKey] = id
							}
						}
					}
				}
			}
			byUser := map[string][]string{}
			coveredSet := map[usagedb.CursorAccountHour]bool{}
			for key, match := range owners {
				hour := usagedb.CursorAccountHour{UserID: match, Start: keyHours[key]}
				byUser[match] = append(byUser[match], key)
				if match != "" {
					coveredSet[hour] = true
				}
			}
			for hour := range ambiguous {
				coveredSet[hour] = true
			}
			for _, hour := range priorHours {
				index := int64(hour.Start.Sub(start) / rosterWindow)
				if membersByWindow[index][hour.UserID] {
					coveredSet[hour] = true
				}
			}
			var covered []usagedb.CursorAccountHour
			for hour := range coveredSet {
				covered = append(covered, hour)
			}
			if err := database.RecordCursorAccountPoll(ctx, byUser, polledAt, covered); err != nil {
				return err
			}
			if err := database.DeleteSyncState(ctx, pendingKey); err != nil {
				return err
			}
		}
	}

imported:
	fmt.Fprintf(os.Stdout,
		"Fetched %d Cursor usage events into the archive\n",
		len(rows),
	)
	return cli.WithHint(attributionErr, "rerun the same command to finish account attribution")
}

func cursorAccountUnresolved(id string, hour time.Time, memberConversation string, storedCount int, fetched map[string]bool, ambiguous map[usagedb.CursorAccountHour]bool) bool {
	if storedCount > 1 && (memberConversation == "" || len(fetched) == 0) || memberConversation == "" && len(fetched) > 1 {
		ambiguous[usagedb.CursorAccountHour{UserID: id, Start: hour, Preserve: true}] = true
		return memberConversation == "" && storedCount > 1 && len(fetched) <= 1
	}
	return false
}

func cursorUsageMemberMatches(conversations map[string]bool, conversation, memberConversation string) bool {
	return memberConversation != "" && memberConversation == conversation || len(conversations) == 1 && (memberConversation == "" || conversation == "")
}

func cursorUsageRow(ev cursorusage.UsageEvent) db.CursorUsageEvent {
	return db.CursorUsageEvent{
		ConversationID:   ev.ConversationID,
		OccurredAt:       ev.Timestamp.UTC().Format(time.RFC3339Nano),
		Model:            ev.Model,
		Kind:             ev.Kind,
		InputTokens:      ev.TokenUsage.InputTokens,
		OutputTokens:     ev.TokenUsage.OutputTokens,
		CacheWriteTokens: ev.TokenUsage.CacheWriteTokens,
		CacheReadTokens:  ev.TokenUsage.CacheReadTokens,
		Charged:          ev.Charged,
		CursorTokenFee:   ev.CursorTokenFee,
		UserID:           ev.UserID,
		UserEmail:        ev.UserEmail,
		IsHeadless:       ev.IsHeadless,
	}
}

func ResolveCursorUsageWindow(
	cfg UsageCursorConfig, loc *time.Location,
) (time.Time, time.Time, error) {
	now := cursorUsageNow().In(loc)
	if cfg.All {
		return time.Unix(0, 0).UTC(), now.UTC(), nil
	}

	startDate := strings.TrimSpace(cfg.Since)
	endDate := strings.TrimSpace(cfg.Until)
	startDate, endDate = service.DefaultDateRange(startDate, endDate, now)

	var start time.Time
	var end time.Time
	var err error

	if startDate != "" {
		start, _, err = timeutil.DateBounds(startDate, loc)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf(
				"invalid since date %q: %w", startDate, err,
			)
		}
	} else {
		start = time.Unix(0, 0).In(loc)
	}

	if endDate != "" {
		_, end, err = timeutil.DateBounds(endDate, loc)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf(
				"invalid until date %q: %w", endDate, err,
			)
		}
		end = end.Add(-time.Millisecond)
	} else {
		end = now
	}

	if start.After(end) {
		return time.Time{}, time.Time{}, fmt.Errorf(
			"since date %q is after until date %q", startDate, endDate,
		)
	}

	return start.UTC(), end.UTC(), nil
}
