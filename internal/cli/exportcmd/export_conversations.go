package exportcmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/exportdb"
)

func newExportConversationsCommand() *cobra.Command {
	command := &cobra.Command{
		Use: "conversations", Short: "Export stored conversation text and changes",
		Long: "Export stored conversation changes and retrieve message text in bounded, revision-checked chunks. " +
			"First walk changes, which lists message IDs and revisions without exporting their text. " +
			"Use cursor to continue an unfinished walk, or checkpoint only after a walk completes. " +
			"Then request message chunks using the returned session ID, message ID, revision, and database ID; keep the same text mode. " +
			"To export a whole session from one archive snapshot, use session. " +
			"Use --images with message or session to list stored images, and image SHA256 to retrieve their bytes. " +
			"These commands emit their own JSON documents without --json. " +
			"Exit 4: archive reconciliation required. Exit 5: message revision changed.",
		Example: "  agentsview export conversations changes --text-mode stored --limit 100\n" +
			"  agentsview export conversations changes --text-mode stored --limit 100 --cursor <cursor>\n" +
			"  agentsview export conversations message <session-id> <message-id> --text-mode stored --revision <revision> --database-id <database-id> --max-bytes 65536\n" +
			"  agentsview export conversations session <session-id> --text-mode visible",
		Args: cobra.NoArgs, SilenceUsage: true,
	}
	command.AddCommand(newConversationChangesCommand(), newConversationMessageCommand(), newConversationSessionCommand(), newConversationImageCommand())
	return command
}

func newConversationChangesCommand() *cobra.Command {
	var options conversationdb.ConversationExportOptions
	command := &cobra.Command{
		Use: "changes", Short: "List changed messages without exporting their text",
		Long: "List changed messages without their text. " +
			"Continue a partial walk with the returned cursor; after the walk finishes, retain its checkpoint for the next changes walk. " +
			"--cursor and --checkpoint are mutually exclusive. " +
			"If the reporting identity changes, discard the cursor or checkpoint and restart from the beginning to refresh locality. " +
			"Keep the text mode consistent with later message retrieval, and preserve reconciliation errors when the archive generation changes.",
		Example: "  agentsview export conversations changes --text-mode stored --limit 100\n" +
			"  agentsview export conversations changes --text-mode stored --limit 100 --checkpoint <checkpoint>",
		Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(command *cobra.Command, _ []string) error {
			if options.Repositories && !options.ToolSummaries {
				return errors.New("--repositories requires --tool-summaries")
			}
			if options.Checkpoint != "" && options.Cursor != "" {
				return errors.New("--checkpoint and --cursor are mutually exclusive")
			}
			if options.Limit < 1 || options.Limit > db.MaxSessionLimit {
				return fmt.Errorf("--limit must be between 1 and %d", db.MaxSessionLimit)
			}
			result, err := exportConversationChanges(command, options)
			if err != nil {
				return writeConversationExportError(command, err)
			}
			return json.MarshalEncode(jsontext.NewEncoder(command.OutOrStdout()), result)
		},
	}
	command.Flags().StringVar(&options.TextMode, "text-mode", "stored", "Text selection: stored or visible prose")
	command.Flags().StringVar(&options.Checkpoint, "checkpoint", "", "Resume after a completed changes walk")
	command.Flags().StringVar(&options.Cursor, "cursor", "", "Continue an unfinished changes walk")
	command.Flags().IntVar(&options.Limit, "limit", db.MaxSessionLimit, "Maximum changes in this page")
	command.Flags().BoolVar(&options.Locality, "include-locality", false, "Include each session's locality")
	command.Flags().BoolVar(&options.ToolSummaries, "tool-summaries", false, "Also list a tool_summary change per session: calls, errors and measured time by tool category, and skills by name")
	command.Flags().BoolVar(&options.Repositories, "repositories", false, "Include repositories in first-touch order (requires --tool-summaries)")
	command.Flags().BoolVar(&options.Machines, "machines", false, "Include each session's originating machine_id and this archive's local_machine_id (requires --text-mode visible)")
	command.Flags().BoolVar(&options.DisplayNames, "display-names", false, "Include each session's display_name (requires --text-mode visible)")
	return command
}

func newConversationMessageCommand() *cobra.Command {
	var options conversationdb.ConversationMessageOptions
	command := &cobra.Command{
		Use: "message SESSION_ID MESSAGE_ID", Short: "Read a bounded chunk of one message revision",
		Long: "Read one bounded chunk of the exact message revision named by a changes result. " +
			"Supply its session ID, message ID, --revision, and --database-id, using the same --text-mode. " +
			"Detected secrets are masked by default; offsets and text_bytes then describe the masked text and redacted is true. " +
			"--reveal returns the stored text unchanged. " +
			"A changed revision or archive generation requires handling the export error before retrying.",
		Example: "  agentsview export conversations message <session-id> <message-id> --text-mode stored --revision <revision> --database-id <database-id> --max-bytes 65536",
		Args:    cobra.ExactArgs(2), SilenceUsage: true,
		RunE: func(command *cobra.Command, args []string) error {
			if options.Revision == "" || options.DatabaseID == "" {
				return errors.New("--revision and --database-id are required; use the values from conversations changes")
			}
			if options.Offset < 0 || options.MaxBytes < 4 {
				return errors.New("--offset must be non-negative and --max-bytes must be at least 4")
			}
			options.SessionID, options.MessageID = args[0], args[1]
			result, err := exportConversationMessage(command, options)
			if err != nil {
				return writeConversationExportError(command, err)
			}
			return json.MarshalEncode(jsontext.NewEncoder(command.OutOrStdout()), result)
		},
	}
	command.Flags().StringVar(&options.TextMode, "text-mode", "stored", "Text selection: stored or visible prose")
	command.Flags().StringVar(&options.Revision, "revision", "", "Expected message revision from the changes listing")
	command.Flags().StringVar(&options.DatabaseID, "database-id", "", "Expected archive generation from the changes listing")
	command.Flags().Int64Var(&options.Offset, "offset", 0, "Starting UTF-8 byte offset from the previous chunk")
	command.Flags().IntVar(&options.MaxBytes, "max-bytes", 64*1024, "Maximum message text bytes in this chunk")
	command.Flags().BoolVar(&options.Images, "images", false, "Include stored image metadata")
	command.Flags().BoolVar(&options.RevealSecrets, "reveal", false, "Show full secret values (unredacted)")
	return command
}

func newConversationSessionCommand() *cobra.Command {
	var options exportdb.ConversationSessionOptions
	command := &cobra.Command{
		Use: "session SESSION_ID", Short: "Write one whole session as JSON lines",
		Long: "Write one session from a single archive snapshot as JSON lines: " +
			"a header, the session and message changes in revision order with text chunks after each readable message, and a trailer. " +
			"The header's revision is the snapshot's archive revision. " +
			"Every session and message change in the stream is at or below that revision. " +
			"The tool_summary record from --tool-summaries has its own revision sequence; compare it only with other tool_summary revisions. " +
			"The trailer gives the message count, including tombstones. " +
			"If the trailer is missing or the count does not match, discard the stream and read the session again. " +
			"The command masks detected secrets by default. " +
			"Pass --reveal to write stored text unchanged. " +
			"Exit 6: the archive has no record of the session.",
		Example: "  agentsview export conversations session <session-id> --text-mode visible\n" +
			"  agentsview export conversations session <session-id> --text-mode visible --tool-summaries --max-bytes 65536",
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(command *cobra.Command, args []string) error {
			if options.Repositories && !options.ToolSummaries {
				return errors.New("--repositories requires --tool-summaries")
			}
			if options.MaxBytes < 4 {
				return errors.New("--max-bytes must be at least 4")
			}
			options.SessionID = args[0]
			encoder := jsontext.NewEncoder(command.OutOrStdout())
			err := exportConversationSession(command, options, func(record any) error {
				return json.MarshalEncode(encoder, record)
			})
			if err != nil {
				return writeConversationExportError(command, err)
			}
			return nil
		},
	}
	command.Flags().StringVar(&options.TextMode, "text-mode", "stored", "Text selection: stored or visible prose")
	command.Flags().IntVar(&options.MaxBytes, "max-bytes", 64*1024, "Maximum bytes of message text per chunk record")
	command.Flags().BoolVar(&options.Locality, "include-locality", false, "Include each session's locality")
	command.Flags().BoolVar(&options.ToolSummaries, "tool-summaries", false, "Include the session's tool_summary record")
	command.Flags().BoolVar(&options.Repositories, "repositories", false, "Include repositories in first-touch order (requires --tool-summaries)")
	command.Flags().BoolVar(&options.Machines, "machines", false, "Include the session's originating machine_id and this archive's local_machine_id in the header (requires --text-mode visible)")
	command.Flags().BoolVar(&options.DisplayNames, "display-names", false, "Include the session's display_name in the header (requires --text-mode visible)")
	command.Flags().BoolVar(&options.Images, "images", false, "Include stored image metadata")
	command.Flags().BoolVar(&options.RevealSecrets, "reveal", false, "Show full secret values (unredacted)")
	return command
}

func exportConversationMessage(command *cobra.Command, options conversationdb.ConversationMessageOptions) (conversationdb.ConversationMessage, error) {
	database, err := openConversationExportDB(command)
	if err != nil {
		return conversationdb.ConversationMessage{}, err
	}
	result, err := database.GetConversationMessage(command.Context(), options)
	database.Close()
	if !errors.Is(err, conversationdb.ErrConversationInitializationRequired) {
		return result, err
	}
	if err := InitializeConversationExport(command); err != nil {
		return conversationdb.ConversationMessage{}, fmt.Errorf("initializing conversation export: %w", err)
	}
	database, err = openConversationExportDB(command)
	if err != nil {
		return conversationdb.ConversationMessage{}, err
	}
	defer database.Close()
	return database.GetConversationMessage(command.Context(), options)
}

// exportConversationSession writes one session from the read-only archive,
// building a cold archive's projection first, as the changes listing does.
func exportConversationSession(command *cobra.Command, options exportdb.ConversationSessionOptions, write func(any) error) error {
	database, err := openConversationExportDB(command)
	if err != nil {
		return err
	}
	err = database.ExportConversationSession(command.Context(), options, write)
	database.Close()
	if !errors.Is(err, conversationdb.ErrConversationInitializationRequired) {
		return err
	}
	if err := InitializeConversationExport(command); err != nil {
		return fmt.Errorf("initializing conversation export: %w", err)
	}
	database, err = openConversationExportDB(command)
	if err != nil {
		return err
	}
	defer database.Close()
	return database.ExportConversationSession(command.Context(), options, write)
}

// exportConversationChanges lists changes from the read-only archive. The first
// export of an archive builds its projection through whichever process owns the
// writer, then reads again.
func exportConversationChanges(command *cobra.Command, options conversationdb.ConversationExportOptions) (conversationdb.ConversationExportResult, error) {
	database, err := openConversationExportDB(command)
	if err != nil {
		return conversationdb.ConversationExportResult{}, err
	}
	result, err := database.ExportConversationChanges(command.Context(), options)
	database.Close()
	if !errors.Is(err, conversationdb.ErrConversationInitializationRequired) {
		return result, err
	}
	if err := InitializeConversationExport(command); err != nil {
		return conversationdb.ConversationExportResult{}, fmt.Errorf("initializing conversation export: %w", err)
	}
	database, err = openConversationExportDB(command)
	if err != nil {
		return conversationdb.ConversationExportResult{}, err
	}
	defer database.Close()
	return database.ExportConversationChanges(command.Context(), options)
}

// InitializeConversationExport asks the daemon that owns the archive to build
// the projection, or builds it directly when no daemon does. It never starts a
// daemon, whose startup sync would change what the export reads.
func InitializeConversationExport(command *cobra.Command) error {
	ctx := command.Context()
	cfg, err := config.LoadPFlagsFor(command.Flags(), config.ScopeLocal)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	waited, err := daemonctl.WaitForBackgroundLaunchBeforeArchiveWrite(ctx, cfg.DataDir, daemonctl.BackgroundAutoStartReadyTimeout)
	if err != nil {
		return err
	}
	if waited && cfg.AuthToken == "" {
		daemonctl.AdoptBackgroundLaunchConfig(&cfg)
	}
	tr, err := daemonctl.DetectClientTransport(ctx, &cfg, daemonctl.BackgroundAutoStartReadyTimeout)
	if err != nil {
		return err
	}
	// A read-only runtime (pg serve, clickhouse serve) does not own the SQLite
	// archive, so it is treated like no daemon; OpenWriteDB still refuses when
	// a writable daemon holds the archive.
	if tr.Mode == daemonctl.TransportHTTP && !tr.ReadOnly {
		api, err := apiclient.NewHTTPClient(tr.URL, cfg.AuthToken, &http.Client{Timeout: 0})
		if err != nil {
			return err
		}
		resp, err := api.PostAPIV1ExportConversationsInitializeWithResponse(ctx)
		if resp != nil && resp.StatusCode != http.StatusOK {
			return errors.New(vectors.DaemonErrorMessage(resp.StatusCode, resp.Body))
		}
		return err
	}
	if tr.DirectIncompatible {
		return daemonctl.DirectIncompatibleDaemonError(tr)
	}
	if tr.DirectReadOnly {
		return cli.ErrLocalDaemonUnreachable
	}
	database, lock, err := daemonctl.OpenWriteDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer daemonctl.CloseWriteDB(database, lock)
	_, err = database.EnsureConversationExportInitialized(ctx)
	return err
}

func openConversationExportDB(command *cobra.Command) (*archivedb.DB, error) {
	appConfig, err := config.LoadPFlagsFor(command.Flags(), config.ScopeLocal)
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	// Exports read without migrating or reparsing the archive. The first
	// changes call builds a cold archive's index through the writer owner.
	database, err := daemonctl.OpenReadOnlyDBAllowScoped(command.Context(), appConfig)
	if err != nil {
		return nil, fmt.Errorf("open local archive: %w", err)
	}
	database.SetAssetsDir(filepath.Join(appConfig.DataDir, "assets"))
	database.SetReportingMachine(appConfig.LocalSessionMachine())
	return database, nil
}

func writeConversationExportError(command *cobra.Command, cause error) error {
	var code int
	result := struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}{}
	switch {
	case errors.Is(cause, conversationdb.ErrConversationInitializationRequired):
		mode, _ := command.Flags().GetString("text-mode")
		return fmt.Errorf("%w; run `agentsview export conversations changes --text-mode %s` first to prepare conversation text", cause, mode)
	case errors.Is(cause, conversationdb.ErrConversationReconciliationRequired):
		code, result.Error = cli.SessionExportCursorResetExitCode, "reconciliation_required"
		result.Message = "conversation checkpoint belongs to another archive generation or predates pruned deletions; reconcile from a new changes walk"
	case errors.Is(cause, exportdb.ErrConversationSessionNotFound):
		code, result.Error = cli.ConversationSessionNotFoundExitCode, "session_not_found"
		result.Message = "the archive has no record of this session"
	case errors.Is(cause, conversationdb.ErrConversationRevisionChanged):
		code, result.Error = cli.ConversationRevisionChangedExitCode, "revision_changed"
		result.Message = "this message revision was superseded; read the next changes cycle for its current state"
	default:
		return conversationUpgradeHint(command, cause)
	}
	if err := json.MarshalEncode(jsontext.NewEncoder(command.ErrOrStderr()), result); err != nil {
		return err
	}
	return cli.WithSilentExitCode(cause, code)
}

// conversationUpgradeHint adds advice to schema errors that do not already carry it.
func conversationUpgradeHint(command *cobra.Command, cause error) error {
	_, hinted := errors.AsType[daemonctl.UpgradeHintedError](cause)
	if !db.IsSchemaUpgradeRequired(cause) || hinted {
		return cause
	}
	cfg, err := config.LoadPFlagsFor(command.Flags(), config.ScopeLocal)
	if err != nil {
		return daemonctl.AppendDaemonRestartUpgradeHint(cause)
	}
	return daemonctl.AppendReadOnlyUpgradeHint(command.Context(), cfg, cause)
}

func newConversationImageCommand() *cobra.Command {
	return &cobra.Command{
		Use: "image SHA256", Short: "Write a stored image to standard output", Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(command *cobra.Command, args []string) error {
			cfg, err := config.LoadPFlagsFor(command.Flags(), config.ScopeLocal)
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			body, _, err := conversationdb.ReadConversationImage(command.Context(), filepath.Join(cfg.DataDir, "assets"), args[0])
			if err != nil {
				return fmt.Errorf("reading image: %w", err)
			}
			_, err = command.OutOrStdout().Write(body)
			return err
		},
	}
}
