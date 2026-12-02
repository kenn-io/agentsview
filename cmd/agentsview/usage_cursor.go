package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/cursorusage"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/timeutil"
)

var newCursorUsageClient = cursorusage.NewClient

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

func newUsageCursorCommand() *cobra.Command {
	var cfg UsageCursorConfig
	cmd := &cobra.Command{
		Use:   "cursor",
		Short: "Ingest Cursor admin usage events",
		Long: "Fetch Cursor organization usage through the configured admin API and store it in the local archive. " +
			"It requires a Cursor admin API key. " +
			"Explicit --email or --user-id overrides the configured member selection.",
		Example:      "  agentsview source cursor sync-usage --since 2026-10-01 --until 2026-10-07",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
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

var cursorUsageNow = time.Now

// applyCursorPending merges overlapping windows and returns a separate older window when they are disjoint.
func applyCursorPending(pending string, start, end time.Time) (time.Time, time.Time, time.Time, time.Time, time.Time) {
	first, last, _ := strings.Cut(pending, ",")
	pendingStart, startErr := time.Parse(time.RFC3339Nano, first)
	pendingEnd, endErr := time.Parse(time.RFC3339Nano, last)
	if startErr != nil || endErr != nil {
		return start, end, time.Time{}, time.Time{}, time.Time{}
	}
	if pendingEnd.Add(time.Millisecond).Before(start) || end.Add(time.Millisecond).Before(pendingStart) {
		return start, end, pendingStart, pendingEnd, pendingEnd.Add(time.Millisecond)
	}
	if pendingStart.Before(start) {
		start = pendingStart
	}
	if pendingEnd.After(end) {
		end = pendingEnd
	}
	return start, end, time.Time{}, time.Time{}, pendingEnd.Add(time.Millisecond)
}

func saveCursorPending(ctx context.Context, database *db.DB, key string, start, end, pendingEnd time.Time) error {
	if pendingEnd.After(end) {
		end = pendingEnd
	}
	return database.SetSyncState(ctx, key, start.UTC().Format(time.RFC3339Nano)+","+end.Add(-time.Millisecond).UTC().Format(time.RFC3339Nano))
}

func finishCursorPending(ctx context.Context, database *db.DB, key string, end, pendingEnd time.Time) error {
	if pendingEnd.After(end) {
		return saveCursorPendingFuture(ctx, database, key, end, pendingEnd)
	}
	return database.DeleteSyncState(ctx, key)
}

func saveCursorPendingFuture(ctx context.Context, database *db.DB, key string, start, end time.Time) error {
	if err := saveCursorPending(ctx, database, key, start, end, end); err != nil {
		return err
	}
	return cursorPendingFutureError()
}

func cursorPendingFutureError() error {
	return withCLIHint(errors.New("Cursor account attribution has hours awaiting a later clock time"), "rerun the same command to finish account attribution")
}

func cursorClosedWindowEnd(start, end, pendingEnd, closedThrough time.Time) (time.Time, error) {
	windowEnd := end.Add(time.Millisecond)
	if windowEnd.After(closedThrough) {
		windowEnd = closedThrough
	}
	if !start.Before(windowEnd) && pendingEnd.After(windowEnd) {
		return windowEnd, cursorPendingFutureError()
	}
	return windowEnd, nil
}

func runUsageCursor(ctx context.Context, cfg UsageCursorConfig) error {
	appCfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		return err
	}
	database, writeLock, err := openWriteDB(
		ctx,
		appCfg,
	)
	if err != nil {
		return err
	}
	defer closeWriteDB(database, writeLock)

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

	start, end, err := resolveCursorUsageWindow(cfg, loc)
	if err != nil {
		return err
	}

	closedThrough := cursorUsageNow().UTC().Truncate(time.Hour)
	var pendingStart, pendingLast, pendingEnd time.Time
	pendingKey := ""
	if email == "" && userID == "" {
		selection := "since=" + strings.TrimSpace(cfg.Since) + ",until=" + strings.TrimSpace(cfg.Until)
		if cfg.All {
			selection = "all"
		}
		pendingKey = db.CursorAttributionPendingPrefix + selection
		pending, err := database.GetSyncState(ctx, pendingKey)
		if err != nil {
			return err
		}
		start, end, pendingStart, pendingLast, pendingEnd = applyCursorPending(pending, start, end)
	}

	return runCursorPendingWindows(ctx, cfg, database, apiKey, email, userID, pendingKey, start, end, pendingStart, pendingLast, pendingEnd, closedThrough, loc)
}

func runCursorPendingWindows(ctx context.Context, cfg UsageCursorConfig, database *db.DB, apiKey, email, userID, key string, start, end, pendingStart, pendingLast, pendingEnd, closedThrough time.Time, loc *time.Location) error {
	extraKey := key + ":later"
	if !pendingStart.IsZero() && pendingStart.After(end) {
		later, err := database.GetSyncState(ctx, extraKey)
		if err != nil {
			return err
		}
		if later != "" {
			return cursorPendingFutureError()
		}
		if err := saveCursorPending(ctx, database, extraKey, pendingStart, pendingEnd, pendingEnd); err != nil {
			return err
		}
		pendingStart, pendingEnd = time.Time{}, time.Time{}
	}
	if !pendingStart.IsZero() {
		if err := runCursorUsageWindow(ctx, cfg, database, apiKey, email, userID, key, pendingStart, pendingLast, pendingEnd, closedThrough, loc); err != nil {
			return err
		}
	}
	if err := runCursorUsageWindow(ctx, cfg, database, apiKey, email, userID, key, start, end, pendingEnd, closedThrough, loc); err != nil {
		return err
	}
	if key == "" {
		return nil
	}
	later, err := database.GetSyncState(ctx, extraKey)
	if err != nil || later == "" {
		return err
	}
	if err := database.SetSyncState(ctx, key, later); err != nil {
		return err
	}
	if err := database.DeleteSyncState(ctx, extraKey); err != nil {
		return err
	}
	_, _, laterStart, laterLast, laterEnd := applyCursorPending(later, start, end)
	if laterStart.IsZero() {
		return cursorPendingFutureError()
	}
	return runCursorUsageWindow(ctx, cfg, database, apiKey, email, userID, key, laterStart, laterLast, laterEnd, closedThrough, loc)
}

func runCursorUsageWindow(ctx context.Context, cfg UsageCursorConfig, database *db.DB, apiKey, email, userID, pendingKey string, start, end, pendingEnd, closedThrough time.Time, loc *time.Location) error {
	pageSize := cfg.PageSize
	if pageSize <= 0 {
		pageSize = 100
	}

	client := newCursorUsageClient(apiKey)
	client.OnRetry = func(page int, err error, wait time.Duration) {
		fmt.Fprintf(os.Stderr, "Cursor usage page %d: %v; retrying in %s\n",
			page, err, wait.Round(time.Second))
	}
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
	fetched := make(map[string]bool, len(events))
	for _, ev := range events {
		row := cursorUsageRow(ev)
		rows = append(rows, row)
		fetched[db.CursorUsageEventDedupKey(row)] = true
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
		windowEnd, err := cursorClosedWindowEnd(start, end, pendingEnd, closedThrough)
		if err != nil {
			return err
		}
		if start.Before(windowEnd) {
			if err := saveCursorPending(ctx, database, pendingKey, start, windowEnd, pendingEnd); err != nil {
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
			ambiguous := map[db.CursorAccountHour]bool{}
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
						if !fetched[key] {
							continue
						}
						keyHours[key] = hour
						if previous, ok := owners[key]; ok && previous != id {
							if previous != "" {
								ambiguous[db.CursorAccountHour{UserID: previous, Start: hour}] = true
							}
							ambiguous[db.CursorAccountHour{UserID: id, Start: hour}] = true
							owners[key] = ""
						} else if !ok {
							owners[key] = id
						}
					}
				}
			}
			byUser := map[string][]string{}
			coveredSet := map[db.CursorAccountHour]bool{}
			for key, match := range owners {
				hour := db.CursorAccountHour{UserID: match, Start: keyHours[key]}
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
			var covered []db.CursorAccountHour
			for hour := range coveredSet {
				covered = append(covered, hour)
			}
			if err := database.RecordCursorAccountPoll(ctx, byUser, polledAt, covered); err != nil {
				return err
			}
			if err := finishCursorPending(ctx, database, pendingKey, windowEnd, pendingEnd); err != nil {
				return err
			}
		}
	}

imported:
	fmt.Fprintf(os.Stdout,
		"Fetched %d Cursor usage events into the archive\n",
		len(rows),
	)
	return withCLIHint(attributionErr, "rerun the same command to finish account attribution")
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

func resolveCursorUsageWindow(
	cfg UsageCursorConfig, loc *time.Location,
) (time.Time, time.Time, error) {
	now := cursorUsageNow().In(loc)
	if cfg.All {
		return time.Unix(0, 0).UTC(), now.UTC(), nil
	}

	startDate := strings.TrimSpace(cfg.Since)
	endDate := strings.TrimSpace(cfg.Until)
	startDate, endDate = defaultUsageDateRange(startDate, endDate, now)

	var start time.Time
	var end time.Time
	var err error

	if startDate != "" {
		start, err = time.ParseInLocation("2006-01-02", startDate, loc)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf(
				"invalid since date %q: %w", startDate, err,
			)
		}
	} else {
		start = time.Unix(0, 0).In(loc)
	}

	if endDate != "" {
		end, err = time.ParseInLocation("2006-01-02", endDate, loc)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf(
				"invalid until date %q: %w", endDate, err,
			)
		}
		end = end.AddDate(0, 0, 1).Add(-time.Millisecond)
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
