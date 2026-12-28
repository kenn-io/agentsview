// ABOUTME: `embeddings` command group — build, switch, list, activate, and retire
// ABOUTME: semantic-search embedding generations, via the daemon or directly.
package vectors

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/recalldb"
	"go.kenn.io/agentsview/internal/vector"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/kit/tui/termtext"
	kitvec "go.kenn.io/kit/vector"
)

// EmbeddingsPollInterval bounds how often the daemon build path polls
// /api/v1/embeddings/status. A package var so tests can shrink it.
var EmbeddingsPollInterval = 2 * time.Second

// directBuildProgressInterval bounds how often the direct build path polls
// the in-process Manager's Status for a progress line. A package var so
// tests can shrink it.
var directBuildProgressInterval = 2 * time.Second

// fingerprintDisplayLen is how many leading characters of a generation
// fingerprint `embeddings list` prints.
const fingerprintDisplayLen = 12

// embeddingsDaemonHTTPClient bounds each individual request the embeddings
// daemon client makes (build/status/list/activate/retire) so a wedged
// daemon cannot hang the CLI forever, matching the timeout other daemon
// HTTP clients in this codebase use (internal/servicehttp/http.go's
// httpBackend.client). This is a per-request timeout, not a deadline on the
// overall command: buildViaDaemon's poll loop issues one status call every
// EmbeddingsPollInterval, so a build that legitimately runs for longer than
// this timeout keeps polling fine — only an individual unresponsive call is
// cut off.
var embeddingsDaemonHTTPClient = &http.Client{Timeout: 30 * time.Second}

// The drain stream stays open until active builds finish. The request context
// cancels it; an overall client timeout would cut off a long-running build.
var embeddingsSwitchDrainHTTPClient = &http.Client{Timeout: 0}

var errNoReachableEmbeddingsDaemon = errors.New("no reachable local agentsview daemon found")

var RestartEmbeddingsDaemon = func(ctx context.Context, out io.Writer) error {
	return daemonctl.RunDaemonRestart(ctx, out, daemonctl.DefaultDaemonCommandDeps())
}

func NewEmbeddingsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "embeddings",
		Short: "Manage the semantic search embedding index",
		Long: "Build and manage the embedding generations used by semantic and hybrid search. " +
			"Configure an embedding provider and the intended storage backend before building. " +
			"Activation and retirement control which generation serves queries.",
		GroupID:      cli.GroupData,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newEmbeddingsBuildCommand())
	cmd.AddCommand(newEmbeddingsSwitchCommand())
	cmd.AddCommand(newEmbeddingsListCommand())
	cmd.AddCommand(newEmbeddingsActivateCommand())
	cmd.AddCommand(newEmbeddingsRetireCommand())
	return cmd
}

func newEmbeddingsSwitchCommand() *cobra.Command {
	var model, apiKeyFile, api string
	var dimension int
	var resetRecipe bool
	cmd := &cobra.Command{
		Use:   "switch <endpoint>",
		Short: "Switch the embedding server and rebuild the index",
		Long: "Switch to one embedding server and rebuild the session index. Before saving, the command sends one sample query and checks the returned vector dimension. The same model keeps its recipe unless you pass --reset-recipe; a new model starts from its defaults. The command waits for Recall builds and rebuilds Recall when its embedding index is enabled.\n\n" +
			"For nomic-embed-text, nomic-embed-text:latest, nomic-embed-text:v1.5, nomic-embed-text-v1.5, nomic-ai/nomic-embed-text-v1.5, and nomic-ai/nomic-embed-text-v1.5-GGUF:F16, queries use \"search_query: \" and documents use \"search_document: \". A model change also caps input at 4000 characters and sets a 2048-token context.\n\n" +
			"For maternion/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M, queries use \"query: \" and documents use \"passage: \".\n\n" +
			"For gemini-embedding-2 and gemini-embedding-2-preview, queries use \"task: search result | query: \" and documents use \"title: none | text: \".",
		Example: "  agentsview index embeddings switch https://host/v1 --model embeddinggemma --dimension 768 --api-key-file ~/.config/agentsview/api-key\n" +
			"  agentsview index embeddings switch http://127.0.0.1:8080 --api kit --model gemini-embedding-2 --dimension 3072 --reset-recipe",
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runEmbeddingsSwitch(
				cmd.Context(), cmd.OutOrStdout(), args[0], model, dimension, apiKeyFile, api, resetRecipe,
			)
		},
	}
	cmd.Flags().StringVar(&model, "model", "", "Embedding model served by the endpoint")
	cmd.Flags().IntVar(&dimension, "dimension", 0, "Length of each returned embedding vector")
	cmd.Flags().StringVar(&apiKeyFile, "api-key-file", "", "File containing the endpoint API key")
	cmd.Flags().StringVar(&api, "api", "", "Endpoint API: openai or kit (default openai)")
	cmd.Flags().BoolVar(&resetRecipe, "reset-recipe", false, "Clear the saved query prefix, document prefix, and input suffix before applying model defaults")
	_ = cmd.MarkFlagRequired("model")
	_ = cmd.MarkFlagRequired("dimension")
	return cmd
}

func runEmbeddingsSwitch(
	ctx context.Context, out io.Writer, endpoint, model string, dimension int, apiKeyFile, api string, resetRecipe bool,
) error {
	cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	if cfg.HostedRawMode() {
		return config.ErrHostedRawMode
	}
	if cfg.ArchiveContent.UsageOnly() {
		return RequireVectorEnabled(cfg)
	}
	stores := []string{"messages"}
	if cfg.Vector.Embed.Recall {
		stores = append(stores, "recall")
	}
	waiting := false

	client, daemonErr := resolveEmbeddingsDaemonClient(ctx, cfg)
	if daemonErr != nil && !errors.Is(daemonErr, errNoReachableEmbeddingsDaemon) {
		return daemonErr
	}
	if daemonErr == nil {
		for _, store := range []string{"messages", "recall"} {
			client.store = store
			if _, err := waitDaemonBuild(ctx, out, client, true, &waiting); err != nil {
				return err
			}
		}
	}
	if apiKeyFile != "" && apiKeyFile != "~" && !strings.HasPrefix(apiKeyFile, "~/") && !filepath.IsAbs(apiKeyFile) {
		apiKeyFile, err = filepath.Abs(apiKeyFile)
		if err != nil {
			return fmt.Errorf("resolving API key file: %w", err)
		}
	}
	candidate, err := cfg.VectorEmbeddingsServerCandidate(endpoint, model, dimension, apiKeyFile, api, resetRecipe)
	if err != nil {
		return fmt.Errorf("validating embedding server: %w", err)
	}
	if err := preflightEmbeddingsServer(ctx, candidate); err != nil {
		return fmt.Errorf("testing embedding server: %w", err)
	}
	directBuildLock, release, err := pauseEmbeddingsSwitchBuilds(ctx, out, cfg, client, daemonErr, &waiting)
	if err != nil {
		return fmt.Errorf("waiting for embedding builds: %w", err)
	}
	defer release()
	defer func() {
		if directBuildLock != nil {
			_ = directBuildLock.Close()
		}
	}()
	if err := cfg.SaveVectorEmbeddingsServer(endpoint, model, dimension, apiKeyFile, api, resetRecipe); err != nil {
		return fmt.Errorf("saving embedding server: %w", err)
	}
	if directBuildLock != nil {
		if err := directBuildLock.Close(); err != nil {
			return fmt.Errorf("releasing embedding build lock: %w", err)
		}
		directBuildLock = nil
	}
	if err := RestartEmbeddingsDaemon(ctx, out); err != nil {
		return fmt.Errorf("embedding server saved, but daemon restart failed: %w; fix it, then rerun 'agentsview index embeddings switch' to start the rebuild", err)
	}

	cfg, err = config.LoadReadOnlyFor(config.ScopeLocal)
	if err != nil {
		return fmt.Errorf("loading config after daemon restart: %w", err)
	}
	client, err = resolveEmbeddingsDaemonClient(ctx, cfg)
	if err != nil {
		return err
	}
	var started, conflicts []vector.BuildRequest
	var buildErrors []error
	for _, store := range stores {
		req := vector.BuildRequest{Store: store}
		if store == vector.MessageIndexSpec().Name {
			req.IncludeAutomated = vector.MessageIndexSpec().NormalizeIncludeAutomated(
				cfg.Vector.IncludeAutomated,
			)
		}
		client.store = daemonEmbeddingStore(store)
		err := client.startBuild(ctx, req)
		if apiErr, ok := errors.AsType[*daemonAPIError](err); ok && apiErr.status == http.StatusNotImplemented {
			status, waitErr := waitDaemonBuild(ctx, out, client, true, &waiting)
			if waitErr == nil && status.Setup != nil && status.Setup.Error != "" {
				buildErrors = append(buildErrors, fmt.Errorf(
					"embedding server saved, but search by meaning could not start: %s; fix it, then rerun 'agentsview index embeddings switch' to start the rebuild",
					status.Setup.Error,
				))
				break
			}
			if waitErr != nil {
				buildErrors = append(buildErrors, fmt.Errorf("starting %s embeddings: %w", store, waitErr))
				continue
			}
			err = client.startBuild(ctx, req)
		}
		if apiErr, ok := errors.AsType[*daemonAPIError](err); ok && apiErr.status == http.StatusConflict {
			conflicts = append(conflicts, req)
		} else if err != nil {
			buildErrors = append(buildErrors, fmt.Errorf("starting %s embeddings: %w", store, err))
		} else {
			started = append(started, req)
		}
	}
	for _, req := range conflicts {
		client.store = daemonEmbeddingStore(req.Store)
		for {
			if _, err := waitDaemonBuild(ctx, out, client, false, &waiting); err != nil {
				buildErrors = append(buildErrors, fmt.Errorf("waiting for %s embeddings: %w", req.Store, err))
				break
			}
			err := client.startBuild(ctx, req)
			apiErr, conflict := errors.AsType[*daemonAPIError](err)
			if !conflict || apiErr.status != http.StatusConflict {
				if err != nil {
					buildErrors = append(buildErrors, fmt.Errorf("starting %s embeddings: %w", req.Store, err))
				} else {
					started = append(started, req)
				}
				break
			}
		}
	}
	for _, req := range started {
		client.store = daemonEmbeddingStore(req.Store)
		if err := pollDaemonBuildStatus(ctx, out, client, false); err != nil {
			buildErrors = append(buildErrors, fmt.Errorf("building %s embeddings: %w", req.Store, err))
		}
	}
	return errors.Join(buildErrors...)
}

// pauseEmbeddingsSwitchBuilds pauses daemon builds, or waits for the direct
// build lock when no daemon is reachable. A compatible daemon that appears
// during the lock wait takes over through the same daemon pause.
func pauseEmbeddingsSwitchBuilds(
	ctx context.Context, out io.Writer, cfg config.Config,
	client embeddingsDaemonClient, daemonErr error, waiting *bool,
) (*runtimestate.WriteOwnerLock, func(), error) {
	if daemonErr != nil {
		waitCtx, stop := context.WithCancel(ctx)
		defer stop()
		lock, err := waitForEmbeddingsWriteLockWithWait(waitCtx, cfg.DataDir, func() {
			if !*waiting {
				fmt.Fprintln(out, "Waiting for the current embedding build or setup to finish…")
				*waiting = true
			}
			if client, daemonErr = resolveEmbeddingsDaemonClient(ctx, cfg); daemonErr == nil {
				stop()
			}
		})
		if err == nil {
			return lock, func() {}, nil
		}
		if daemonErr != nil || ctx.Err() != nil {
			return nil, nil, err
		}
	}
	release, err := client.pauseBuilds(ctx, out, waiting)
	return nil, release, err
}

func waitForEmbeddingsWriteLock(
	ctx context.Context, out io.Writer, dataDir string, waiting *bool,
) (*runtimestate.WriteOwnerLock, error) {
	return waitForEmbeddingsWriteLockWithWait(ctx, dataDir, func() {
		if waiting != nil && !*waiting {
			fmt.Fprintln(out, "Waiting for the current embedding build or setup to finish…")
			*waiting = true
		}
	})
}

func waitForEmbeddingsWriteLockWithWait(
	ctx context.Context, dataDir string, onWait func(),
) (*runtimestate.WriteOwnerLock, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		lock, err := runtimestate.TryAcquireNamedLock(dataDir, runtimestate.VectorsWriteLockFile)
		if err == nil {
			return lock, nil
		}
		if _, held := errors.AsType[runtimestate.WriteOwnerLockHeldError](err); !held {
			return nil, err
		}
		if onWait != nil {
			onWait()
		}
		timer := time.NewTimer(daemonctl.VectorsWriteLockRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func preflightEmbeddingsServer(ctx context.Context, embeddings config.VectorEmbeddingsConfig) error {
	encode, err := NewVectorQueryEncoder(embeddings, "default")
	if err != nil {
		return err
	}
	// The encoder rejects a response whose vector count or length is wrong.
	_, err = encode.Encode(ctx, []string{"AgentsView embedding server check"})
	return err
}

// EmbeddingsBuildOptions holds the parsed `embeddings build` flags.
type EmbeddingsBuildOptions struct {
	Store         string
	FullRebuild   bool
	Backstop      bool
	RepairInvalid bool
	Yes           bool
	// IncludeAutomated is the --include-automated flag's parsed value; only
	// meaningful when IncludeAutomatedSet is true (see that field).
	IncludeAutomated bool
	// IncludeAutomatedSet reports whether --include-automated was
	// explicitly passed (cmd.Flags().Changed), overriding
	// [vector].include_automated to IncludeAutomated's parsed value (true or
	// false) for this one build.
	IncludeAutomatedSet bool
	// Using names the [vector.embeddings.servers.<name>] entry this build
	// encodes against; empty uses default_server.
	Using string
}

func newEmbeddingsBuildCommand() *cobra.Command {
	var opts EmbeddingsBuildOptions
	cmd := &cobra.Command{
		Use:          "build",
		Short:        "Build or refresh the embedding index",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.IncludeAutomatedSet = cmd.Flags().Changed("include-automated")
			return RunEmbeddingsBuild(
				cmd.Context(), cmd.OutOrStdout(), cmd.InOrStdin(), opts,
			)
		},
	}
	cmd.Flags().BoolVar(&opts.FullRebuild, "full-rebuild", false,
		"Re-embed every document, even ones already embedded under the active generation")
	cmd.Flags().BoolVar(&opts.Backstop, "backstop", false,
		"Force a full mirror reconciliation scan without forcing a re-embed")
	cmd.Flags().BoolVar(&opts.RepairInvalid, "repair-invalid", false,
		"Regenerate only documents with malformed, non-finite, or zero-norm stored vectors")
	cmd.Flags().BoolVar(&opts.Yes, "yes", false,
		"Skip the full-rebuild confirmation prompt; setup still asks before sending text to a configured provider")
	cmd.Flags().StringVar(&opts.Using, "using", "",
		"Named embeddings server from [vector.embeddings.servers] to run this "+
			"build against (default: the config's default_server)")
	cmd.Flags().BoolVar(&opts.IncludeAutomated, "include-automated", false,
		"Override [vector].include_automated for this build only: bare "+
			"--include-automated embeds roborev-tagged or prompt-pattern matched runs "+
			"too, and --include-automated=false force-excludes them even if "+
			"the config default is true. Prefer setting the config key for "+
			"scheduled builds: mixing this flag with a different config "+
			"default flips the index's scope on every other build, forcing "+
			"a full mirror reconciliation each time.")
	cmd.Flags().StringVar(&opts.Store, "store", "",
		"Embedding store to build (default: messages)")
	cmd.MarkFlagsMutuallyExclusive("full-rebuild", "repair-invalid")
	cmd.MarkFlagsMutuallyExclusive("backstop", "repair-invalid")
	return cmd
}

func newEmbeddingsListCommand() *cobra.Command {
	var store string
	cmd := &cobra.Command{
		Use:          "list",
		Short:        "List embedding generations",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runEmbeddingsList(
				cmd.Context(), cmd.OutOrStdout(), cli.OutputFormat(cmd) == "json", store,
			)
		},
	}
	cli.RegisterFormatFlags(cmd.Flags())
	cmd.Flags().StringVar(&store, "store", "",
		"Embedding store to operate on (default: messages)")
	return cmd
}

func newEmbeddingsActivateCommand() *cobra.Command {
	var force bool
	var store string
	cmd := &cobra.Command{
		Use:          "activate <id>",
		Short:        "Activate an embedding generation",
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := ParseGenerationID(args[0])
			if err != nil {
				return err
			}
			return runEmbeddingsGenerationAction(
				cmd.Context(), cmd.OutOrStdout(), id, force, false, store,
			)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false,
		"Activate even if the generation has incomplete coverage")
	cmd.Flags().StringVar(&store, "store", "",
		"Embedding store to operate on (default: messages)")
	return cmd
}

func newEmbeddingsRetireCommand() *cobra.Command {
	var force bool
	var store string
	cmd := &cobra.Command{
		Use:          "retire <id>",
		Short:        "Retire an embedding generation",
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := ParseGenerationID(args[0])
			if err != nil {
				return err
			}
			return runEmbeddingsGenerationAction(
				cmd.Context(), cmd.OutOrStdout(), id, force, true, store,
			)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false,
		"Retire even if the generation is currently active")
	cmd.Flags().StringVar(&store, "store", "",
		"Embedding store to operate on (default: messages)")
	return cmd
}

// vectorStoreSpec resolves an `--store` name against the registered
// embedding stores. There is one registry entry per store; a PR adding a
// new store registers its spec here and extends the daemon embeddings API
// alongside it.
func vectorStoreSpec(name string) (vector.IndexSpec, error) {
	specs := map[string]vector.IndexSpec{
		vector.MessageIndexSpec().Name: vector.MessageIndexSpec(),
		vector.RecallIndexSpec().Name:  vector.RecallIndexSpec(),
	}
	if name == "" {
		name = vector.MessageIndexSpec().Name
	}
	spec, ok := specs[name]
	if !ok {
		names := slices.Sorted(maps.Keys(specs))
		return vector.IndexSpec{}, fmt.Errorf(
			"unknown embedding store %q (known stores: %s)", name, strings.Join(names, ", "))
	}
	return spec, nil
}

func ParseGenerationID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid generation id %q: %w", raw, err)
	}
	return id, nil
}

const SemanticSearchSetupHint = "run 'agentsview index embeddings build' or turn it on in Settings → Embeddings → Turn on"

// RequireVectorEnabled rejects every embeddings subcommand up front when
// [vector] is not configured, with the exact message the brief specifies.
func RequireVectorEnabled(cfg config.Config) error {
	if cfg.ArchiveContent.UsageOnly() {
		return fmt.Errorf("%w: embeddings require transcript content", db.ErrArchiveContentExcluded)
	}
	if !cfg.Vector.Enabled {
		return errors.New(
			"vector search is not enabled: " + SemanticSearchSetupHint,
		)
	}
	return nil
}

// VectorGeneration maps the configured embeddings model to the kit
// Generation identity Build/Fill fingerprint against. Defined once here so
// the daemon serve wiring (Task 16) can reuse the exact same mapping.
// doc_unit_scheme and chunk_overlap_chars are part of the fingerprint so
// that changing either value cuts a new generation. Run caps preserve
// run_v1 and reuse embeddings by content hash; run_max_runes metadata and
// mirror schema version "4" track the cap separately.
func VectorGeneration(c config.VectorEmbeddingsConfig) kitvec.Generation {
	params := map[string]string{
		"max_input_chars":     strconv.Itoa(c.MaxInputChars),
		"doc_unit_scheme":     "run_v1",
		"chunk_overlap_chars": strconv.Itoa(vector.ChunkOverlap(c.MaxInputChars)),
	}
	// input_suffix joins the fingerprint only when set: an empty suffix must
	// hash identically to configs written before the key existed, so adding
	// the field does not orphan every existing generation.
	if c.InputSuffix != "" {
		params["input_suffix"] = c.InputSuffix
	}
	// Role-aware prefixes join only when set so the empty defaults preserve
	// every generation fingerprint created before these keys existed. The
	// query and document recipe is fingerprinted as one unit: changing either
	// requires a new generation before semantic search resumes.
	if c.QueryPrefix != "" {
		params["query_prefix"] = c.QueryPrefix
	}
	if c.DocumentPrefix != "" {
		params["document_prefix"] = c.DocumentPrefix
	}
	// request_dimensions likewise joins only when enabled. Reduced vectors
	// are renormalized prefixes, not byte-identical to a native embedding of
	// the same length, so flipping the flag must cut a new generation even
	// when the dimension value itself is unchanged.
	if c.RequestDimensions {
		params["request_dimensions"] = "true"
	}
	return kitvec.Generation{
		Model:      c.Model,
		Dimensions: c.Dimension,
		Params:     params,
	}
}

func RecallVectorGeneration(
	c config.VectorEmbeddingsConfig, extractionFingerprint string,
) kitvec.Generation {
	gen := VectorGeneration(c)
	gen.Params["doc_unit_scheme"] = "recall_entry_v2"
	gen.Params[vector.CorpusFingerprintParam] = extractionFingerprint
	return gen
}

// VectorSpace describes gen's embedding space with kit's shared descriptor.
// Generations stay keyed by agentsview's own fingerprint, which covers both
// the vector space and the input recipe (unit scheme, chunk size and overlap,
// corpus), so Legacy holds gen's fingerprint and existing generations keep
// matching without a re-embed. A genuine model or recipe change produces a
// different fingerprint and still cuts a new generation.
func VectorSpace(c config.VectorEmbeddingsConfig, gen kitvec.Generation) embedmodel.Descriptor {
	return embedmodel.Descriptor{
		Model: c.EmbedModel(),
		Roles: c.EmbedRoles(),
		Input: embedconfig.InputLimits{
			Recipe: fmt.Sprintf("agentsview/%s/max_input_chars=%s/chunk_overlap_chars=%s",
				gen.Params["doc_unit_scheme"], gen.Params["max_input_chars"],
				gen.Params["chunk_overlap_chars"]),
			ContentID: gen.Params[vector.CorpusFingerprintParam],
		},
		Legacy: []string{gen.Fingerprint()},
	}
}

type vectorEncoder struct {
	Encode kitvec.EncodeFunc
	// Prepare, when set, fails before a build scans its source if the
	// encoder cannot run; see vector.ManagedEncoder.Prepare.
	Prepare  func(context.Context) error
	Endpoint func(context.Context) (string, error)
}

// NewVectorEncoder builds the embeddings encoder for role on one named
// server ("" means the default), combining the global model identity with
// that server's transport settings.
func NewVectorEncoder(
	c config.VectorEmbeddingsConfig, serverName string, role embedconfig.Role, retryRateLimits bool,
) (vectorEncoder, error) {
	name, server, err := c.Server(serverName)
	if err != nil {
		return vectorEncoder{}, err
	}
	if server.Endpoint == "" {
		return lazyLocalEncoder(c, name, server, role, retryRateLimits), nil
	}
	transport, err := server.EmbedTransport()
	if err != nil {
		return vectorEncoder{}, fmt.Errorf("[vector.embeddings.servers.%s] %w", name, err)
	}
	apiKey, err := server.APIKey()
	if err != nil {
		return vectorEncoder{}, fmt.Errorf("[vector.embeddings.servers.%s] %w", name, err)
	}
	cfg := vectorEncoderConfig(c, server, transport, apiKey, retryRateLimits)
	enc, err := vector.NewEncoder(cfg, role)
	if err != nil {
		return vectorEncoder{}, fmt.Errorf("[vector.embeddings.servers.%s] %w", name, err)
	}
	if role == embedconfig.RoleQuery {
		return vectorEncoder{Encode: enc, Endpoint: func(context.Context) (string, error) { return server.EmbedDeployment().Canonical() }}, nil
	}
	// The reachability probe must not retry 429s: a rate limit proves the
	// server is up, and retrying would block until ctx expires.
	cfg.RetryRateLimits = false
	probe, err := vector.NewEncoder(cfg, role)
	if err != nil {
		return vectorEncoder{}, fmt.Errorf("[vector.embeddings.servers.%s] %w", name, err)
	}
	var mu sync.Mutex
	var failures, cleared uint64
	return vectorEncoder{
		Encode: func(ctx context.Context, texts []string) ([][]float32, error) {
			out, err := enc(ctx, texts)
			if _, ok := errors.AsType[*embedclient.TransportError](err); ok && ctx.Err() == nil {
				mu.Lock()
				failures++
				mu.Unlock()
			}
			return out, err
		},
		Prepare: func(ctx context.Context) error {
			mu.Lock()
			recorded := failures
			pending := recorded != cleared
			mu.Unlock()
			if !pending {
				return nil
			}
			_, err := probe(ctx, []string{"test"})
			if _, transport := errors.AsType[*embedclient.TransportError](err); err != nil && (transport || ctx.Err() != nil) {
				return err
			}
			mu.Lock()
			cleared = max(cleared, recorded)
			mu.Unlock()
			return nil
		},
		Endpoint: func(context.Context) (string, error) { return server.EmbedDeployment().Canonical() },
	}, nil
}

// vectorEncoderConfig assembles the kit encoder config for one server.
func vectorEncoderConfig(
	c config.VectorEmbeddingsConfig, server config.VectorEmbeddingsServerConfig,
	transport embedconfig.Transport, apiKey string, retryRateLimits bool,
) vector.EncoderConfig {
	var warmClient *http.Client
	if !server.Local && server.EmbedDeployment().API != embedconfig.APIKit {
		if endpoint, endpointErr := server.EmbedDeployment().Canonical(); endpointErr == nil {
			warmClient = warmEmbeddingClient(endpoint, c.Model, transport.ApplyDefaults().Timeout)
		}
	}
	return vector.EncoderConfig{
		Model:               c.EmbedModel(),
		Roles:               c.EmbedRoles(),
		Deployment:          server.EmbedDeployment(),
		Transport:           transport,
		HTTP:                warmClient,
		APIKey:              apiKey,
		OllamaMetalRecovery: server.OllamaCPUFallback,
		MaxRetries:          server.MaxRetries,
		RetryRateLimits:     retryRateLimits,
	}
}

// NewVectorQueryEncoder builds the default or named server encoder used only
// for search queries. Queries are latency-sensitive, so a 429 fails fast
// through the normal MaxRetries budget rather than retrying indefinitely.
func NewVectorQueryEncoder(
	c config.VectorEmbeddingsConfig, serverName string,
) (vectorEncoder, error) {
	return NewVectorEncoder(c, serverName, embedconfig.RoleQuery, false)
}

// newVectorDocumentEncoder builds the default or named server encoder used
// only for document builds and repairs. Document builds are long-running and
// durable (progress survives a restart), so a 429 is retried until it clears
// rather than aborting the whole build.
func newVectorDocumentEncoder(
	c config.VectorEmbeddingsConfig, serverName string,
) (vectorEncoder, error) {
	return NewVectorEncoder(c, serverName, embedconfig.RoleDocument, true)
}

// VectorDocumentEncoderSet builds one document encoder per available
// embeddings server, so a Manager can run any build against the server the
// request names without sharing the query recipe.
func VectorDocumentEncoderSet(c config.VectorEmbeddingsConfig) (vector.EncoderSet, error) {
	names := c.ServerNames()
	set := vector.EncoderSet{
		Default: c.ResolvedDefaultServer(),
		ByName:  make(map[string]vector.ManagedEncoder, len(names)),
	}
	for _, name := range names {
		_, server, err := c.Server(name)
		if err != nil {
			return vector.EncoderSet{}, err
		}
		enc, err := newVectorDocumentEncoder(c, name)
		if err != nil {
			return vector.EncoderSet{}, err
		}
		batchSize, concurrency := server.FillShape()
		set.ByName[name] = vector.ManagedEncoder{
			Encode:  enc.Encode,
			Prepare: enc.Prepare,
			Settings: vector.EncodeSettings{
				BatchSize:          batchSize,
				ModelContextTokens: c.ModelContextTokens,
				MaxBatchTokens:     server.MaxBatchTokens,
				Concurrency:        concurrency,
			},
		}
	}
	return set, nil
}

// RunEmbeddingsBuild enables search when needed and runs a build through
// the writable local daemon or directly against the archive.
func RunEmbeddingsBuild(
	ctx context.Context, out io.Writer, in io.Reader, opts EmbeddingsBuildOptions,
) error {
	cfg, err := daemonctl.LoadDaemonClientConfig(config.ScopeVector)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	if cfg.HostedRawMode() {
		return config.ErrHostedRawMode
	}
	if cfg.ArchiveContent.UsageOnly() {
		return RequireVectorEnabled(cfg)
	}
	needsSetup := !cfg.Vector.Enabled
	flag := ""
	switch {
	case opts.FullRebuild:
		flag = "full-rebuild"
	case opts.Backstop:
		flag = "backstop"
	case opts.RepairInvalid:
		flag = "repair-invalid"
	case opts.Using != "":
		flag = "using"
	case strings.TrimSpace(opts.Store) != "" && strings.TrimSpace(opts.Store) != "messages":
		flag = "store"
	case opts.IncludeAutomatedSet:
		flag = "include-automated"
	}
	var activeClient embeddingsDaemonClient
	active := false
	if needsSetup && flag != "" {
		activeClient, active = activeEmbeddingsDaemon(ctx, cfg)
		if active {
			needsSetup = false
		}
	}
	if !needsSetup && flag != "" {
		_, needsSetup = daemonSetupClient(ctx, cfg)
	}
	if needsSetup {
		if flag != "" {
			problem, action := "search by meaning is off", "turn it on"
			if cfg.Vector.Enabled {
				problem, action = "search setup is incomplete", "finish setup"
			}
			return fmt.Errorf("%s: %s with 'agentsview index embeddings build' (no build flags) or Settings → Embeddings → Turn on, then rerun with --%s", problem, action, flag)
		}
		tr, err := daemonctl.EnsureTransport(ctx, &cfg, daemonctl.IntentArchiveWrite, 0)
		if err != nil {
			return err
		}
		if tr.Mode != daemonctl.TransportHTTP || tr.ReadOnly {
			return errors.New("search setup requires a writable daemon; start it with `agentsview daemon start` and retry `agentsview index embeddings build`, or use Settings → Embeddings → Turn on")
		}
		cfg.Vector.Embeddings, err = cfg.VectorSetupEmbeddings()
		if err != nil {
			return err
		}
		client := embeddingsDaemonClient{baseURL: tr.URL, token: cfg.AuthToken, store: daemonEmbeddingStore("messages")}
		return setupEmbeddingsBuild(ctx, out, bufio.NewScanner(in), cfg, client)
	}
	spec, err := vectorStoreSpec(opts.Store)
	if err != nil {
		return err
	}

	includeAutomated := cfg.Vector.IncludeAutomated
	if opts.IncludeAutomatedSet {
		includeAutomated = opts.IncludeAutomated
	}
	includeAutomated = spec.NormalizeIncludeAutomated(includeAutomated)

	confirmation := bufio.NewScanner(in)
	if opts.FullRebuild && !opts.Yes {
		proceed, err := confirmFullRebuild(
			ctx, confirmation, out, cfg, includeAutomated, spec.Name,
		)
		if err != nil {
			return err
		}
		if !proceed {
			fmt.Fprintln(out, "Aborted.")
			return nil
		}
	}
	if !active {
		if err := prepareLocalEmbeddings(ctx, cfg, opts.Using, out); err != nil {
			return err
		}
	}

	req := vector.BuildRequest{
		Store:            strings.TrimSpace(opts.Store),
		FullRebuild:      opts.FullRebuild,
		Backstop:         opts.Backstop,
		RepairInvalid:    opts.RepairInvalid,
		IncludeAutomated: includeAutomated,
		Using:            opts.Using,
	}
	if active {
		activeClient.store = daemonEmbeddingStore(spec.Name)
		return buildViaDaemon(ctx, out, activeClient, req)
	}
	if runtimestate.IsLocalDaemonActive(ctx, cfg.DataDir, cfg.AuthToken) {
		err := runEmbeddingsBuildDaemon(ctx, out, cfg, req)
		if apiErr, ok := errors.AsType[*daemonAPIError](err); ok && apiErr.status == http.StatusNotImplemented && flag == "" {
			if client, pending := daemonSetupClient(ctx, cfg); pending {
				return setupEmbeddingsBuild(ctx, out, confirmation, cfg, client)
			}
		}
		return err
	}
	return RunEmbeddingsBuildDirect(ctx, out, cfg, req)
}

// confirmFullRebuild prints and reads the "This re-embeds all N documents."
// confirmation prompt, where N is the current count of embeddable unit
// documents (user messages and assistant runs) in the archive under
// includeAutomated's scope — the exact set a full rebuild re-embeds.
func confirmFullRebuild(
	ctx context.Context, in *bufio.Scanner, out io.Writer, cfg config.Config,
	includeAutomated bool, store string,
) (bool, error) {
	n, err := countEmbeddingStoreUnits(ctx, cfg, includeAutomated, store)
	if err != nil {
		return false, fmt.Errorf("counting documents: %w", err)
	}
	msg := fmt.Sprintf("This re-embeds all %d documents. Continue?", n)
	return cli.ConfirmScanned(in, out, msg), nil
}

func countEmbeddingStoreUnits(
	ctx context.Context, cfg config.Config, includeAutomated bool, store string,
) (int, error) {
	archiveDB, err := daemonctl.OpenReadOnlyDB(ctx, cfg)
	if err != nil {
		return 0, err
	}
	defer archiveDB.Close()

	source, _, _, err := embeddingBuildTarget(ctx, archiveDB, cfg, store)
	if err != nil {
		return 0, err
	}
	var n int
	roles := cfg.Vector.Roles
	if store == vector.RecallIndexSpec().Name {
		roles = nil
	}
	if _, err := source.ScanEmbeddableUnits(
		ctx, "", includeAutomated, cfg.Vector.Agents, vector.RunMaxRunes(cfg.Vector.Embeddings.MaxInputChars), func(u db.EmbeddableUnit) error {
			if vector.UnitKindIncluded(roles, u.Kind) {
				n++
			}
			return nil
		},
	); err != nil {
		return 0, err
	}
	return n, nil
}

// RunEmbeddingsBuildDirect acquires the vectors write lock, opens the
// archive read-only (so it never competes with a daemon for the SQLite
// write lock) and vectors.db read-write, and runs one build synchronously.
func RunEmbeddingsBuildDirect(
	ctx context.Context, out io.Writer, cfg config.Config, req vector.BuildRequest,
) error {
	lock, err := runtimestate.TryAcquireNamedLock(cfg.DataDir, runtimestate.VectorsWriteLockFile)
	if err != nil {
		return err
	}
	defer lock.Close()

	archiveDB, err := daemonctl.OpenReadOnlyDB(ctx, cfg)
	if err != nil {
		return fmt.Errorf("opening archive database: %w", err)
	}
	defer archiveDB.Close()

	spec, err := vectorStoreSpec(req.Store)
	if err != nil {
		return err
	}
	ix, err := vector.OpenSpec(
		ctx, cfg.Vector.ResolvedDBPath(cfg.DataDir), spec, false,
		cfg.Vector.Embeddings.MaxInputChars,
	)
	if err != nil {
		return fmt.Errorf("opening vectors.db: %w", err)
	}
	defer ix.Close()

	encoders, err := VectorDocumentEncoderSet(cfg.Vector.Embeddings)
	if err != nil {
		return err
	}

	m := embeddingManager(ix, archiveDB, encoders, cfg, spec.Name, nil)
	return runDirectBuild(ctx, out, m, req)
}

type recallEmbeddingSource struct {
	db *archivedb.DB
}

func (s recallEmbeddingSource) ScanEmbeddableUnits(
	ctx context.Context, since string, _ bool, _ []string, _ int,
	fn func(db.EmbeddableUnit) error,
) (string, error) {
	return s.db.ScanRecallEmbeddingUnits(
		ctx, since, fn,
	)
}

const importedOnlyRecallCorpusFingerprint = "no-active-extraction-v1"

func recallCorpusFingerprint(ctx context.Context, database *archivedb.DB) (string, error) {
	generations, err := database.ExtractGenerations(ctx)
	if err != nil {
		return "", err
	}
	for _, generation := range generations {
		if generation.State == recalldb.ExtractGenerationActive {
			return generation.Fingerprint, nil
		}
	}
	return importedOnlyRecallCorpusFingerprint, nil
}

func embeddingBuildTarget(
	ctx context.Context, database *archivedb.DB, cfg config.Config, store string,
) (vector.UnitSource, kitvec.Generation, string, error) {
	if store != vector.RecallIndexSpec().Name {
		return database, VectorGeneration(cfg.Vector.Embeddings), "", nil
	}
	fingerprint, err := recallCorpusFingerprint(ctx, database)
	if err != nil {
		return nil, kitvec.Generation{}, "", err
	}
	revision, err := database.RecallCorpusRevision(ctx)
	if err != nil {
		return nil, kitvec.Generation{}, "", err
	}
	return recallEmbeddingSource{db: database},
		RecallVectorGeneration(cfg.Vector.Embeddings, fingerprint), revision, nil
}

func embeddingManager(
	ix *vector.Index, database *archivedb.DB, encoders vector.EncoderSet,
	cfg config.Config, store string, endpoint func(context.Context) (string, error),
) *vector.Manager {
	if store != vector.RecallIndexSpec().Name {
		gen := VectorGeneration(cfg.Vector.Embeddings)
		target := vector.BuildTarget{
			Source: database, Generation: gen, Agents: cfg.Vector.Agents, Roles: cfg.Vector.Roles,
			SettleAfter: cfg.Vector.Embed.SettleAfter,
			Space:       VectorSpace(cfg.Vector.Embeddings, gen),
		}
		return vector.NewResolvingManager(
			ix, encoders, gen,
			func(context.Context) (vector.BuildTarget, error) { return target, nil },
			vector.SearchReport{Endpoint: endpoint},
		)
	}
	return vector.NewResolvingManager(
		ix,
		encoders,
		RecallVectorGeneration(cfg.Vector.Embeddings, ""),
		func(ctx context.Context) (vector.BuildTarget, error) {
			source, generation, revision, err := embeddingBuildTarget(
				ctx, database, cfg, store,
			)
			return vector.BuildTarget{
				Source: source, Generation: generation, CorpusRevision: revision,
				Space: VectorSpace(cfg.Vector.Embeddings, generation),
			}, err
		}, vector.SearchReport{Endpoint: endpoint, RevisionFresh: recallSearcherAdapter{cfg: cfg}.revisionFresh},
	)
}

// runDirectBuild runs m.TryBuild synchronously on a background goroutine
// while the caller's goroutine polls m.Status at directBuildProgressInterval
// to print progress lines, then prints the final summary once the build
// completes.
func runDirectBuild(
	ctx context.Context, out io.Writer, m *vector.Manager, req vector.BuildRequest,
) error {
	type outcome struct {
		started bool
		err     error
	}
	resultCh := make(chan outcome, 1)
	go func() {
		started, err := m.TryBuild(ctx, req)
		resultCh <- outcome{started: started, err: err}
	}()

	ticker := time.NewTicker(directBuildProgressInterval)
	defer ticker.Stop()
	var progress buildProgressPrinter
	for {
		select {
		case res := <-resultCh:
			if !res.started {
				return errors.New("a build is already running")
			}
			if status := m.Status(); status.LastResult != nil {
				printBuildSummary(out, *status.LastResult)
			}
			if res.err != nil {
				return res.err
			}
			return nil
		case <-ticker.C:
			if status := m.Status(); status.Running {
				progress.print(out, status.Phase, status.Done, status.Total)
			}
		}
	}
}

// runEmbeddingsBuildDaemon resolves the local daemon and runs the build
// through its HTTP API.
func runEmbeddingsBuildDaemon(
	ctx context.Context, out io.Writer, cfg config.Config, req vector.BuildRequest,
) error {
	client, err := resolveEmbeddingsDaemonClient(ctx, cfg)
	if err != nil {
		return err
	}
	client.store = daemonEmbeddingStore(req.Store)
	return buildViaDaemon(ctx, out, client, req)
}

// buildViaDaemon starts a build via POST /build, printing a status line
// instead of failing when one is already running (409), then polls
// /status until the build stops running.
func buildViaDaemon(
	ctx context.Context, out io.Writer, client embeddingsDaemonClient, req vector.BuildRequest,
) error {
	if err := client.startBuild(ctx, req); err != nil {
		apiErr, hasApiErr := errors.AsType[*daemonAPIError](err)
		if hasApiErr && apiErr.status == http.StatusConflict {
			fmt.Fprintln(out, "a build is already running (daemon)")
		} else {
			return err
		}
	}
	return pollDaemonBuildStatus(ctx, out, client, false)
}

// pollDaemonBuildStatus polls the daemon's build status at
// EmbeddingsPollInterval, printing a progress line on every poll while the
// build is running, until it reports Running == false.
func pollDaemonBuildStatus(
	ctx context.Context, out io.Writer, client embeddingsDaemonClient, setup bool,
) error {
	status, err := waitDaemonBuild(ctx, out, client, setup, nil)
	if err != nil {
		return err
	}
	if setup && status.Setup != nil && status.Setup.Action != "" && status.Setup.Error != "" {
		return errors.New(status.Setup.Error)
	}
	return finalizeBuildStatus(out, status)
}

func waitDaemonBuild(
	ctx context.Context, out io.Writer, client embeddingsDaemonClient, setup bool, waiting *bool,
) (vector.BuildStatus, error) {
	var progress buildProgressPrinter
	for {
		status, err := client.status(ctx)
		if err != nil {
			return status, err
		}
		busy := setup && status.Setup != nil && status.Setup.Busy
		if !status.Running && !busy {
			return status, nil
		}
		if waiting != nil && !*waiting {
			fmt.Fprintln(out, "Waiting for the current embedding build or setup to finish…")
			*waiting = true
		}
		if setup && status.Setup != nil && status.Setup.Busy && status.Setup.TotalBytes > 0 {
			progress.printDownload(out, status.Setup.DownloadedBytes, status.Setup.TotalBytes)
		}
		if !busy {
			progress.print(out, status.Phase, status.Done, status.Total)
		}
		select {
		case <-ctx.Done():
			return status, ctx.Err()
		case <-time.After(EmbeddingsPollInterval):
		}
	}
}

// finalizeBuildStatus reports a stopped build's outcome. LastResult prints
// the same final summary the direct path prints, including partial results
// from a failed attempt; a non-empty LastError then becomes the returned
// non-zero-exit error.
func finalizeBuildStatus(out io.Writer, status vector.BuildStatus) error {
	if status.LastResult != nil {
		printBuildSummary(out, *status.LastResult)
	}
	if status.LastError != "" {
		return errors.New(status.LastError)
	}
	return nil
}

// buildProgressPrinter deduplicates the per-poll progress lines: both build
// paths poll on a fixed interval and the status often has not moved between
// polls, which used to print the same line dozens of times (worst during the
// scan phase, where every poll rendered an identical "0/0 chunks").
type buildProgressPrinter struct {
	printed   bool
	lastPhase string
	lastDone  int64
	lastTotal int64
}

func (p *buildProgressPrinter) print(w io.Writer, phase string, done, total int64) {
	if p.printed && phase == p.lastPhase && done == p.lastDone && total == p.lastTotal {
		return
	}
	p.printed = true
	p.lastPhase, p.lastDone, p.lastTotal = phase, done, total
	printBuildProgress(w, phase, done, total)
}

func (p *buildProgressPrinter) printDownload(w io.Writer, done, total int64) {
	percent := done * 100 / max(total, 1)
	if p.printed && p.lastPhase == "download" && p.lastDone == percent && p.lastTotal == total {
		return
	}
	p.printed, p.lastPhase, p.lastDone, p.lastTotal = true, "download", percent, total
	fmt.Fprintf(w, "Download: %d%% of %d MB\n", percent, downloadMegabytes(total))
}

// printBuildProgress writes one progress line for either build path. Before
// the embedding fill starts, the build scans the archive to reconcile the
// mirror and chunk totals are not known yet; printing the chunk counters
// there would render a misleading "0/0 chunks" for the whole scan, so any
// non-embedding report without a total prints the scan line instead (an
// empty phase covers daemons predating the scanning phase report).
func printBuildProgress(w io.Writer, phase string, done, total int64) {
	if phase != "embedding" && total == 0 {
		fmt.Fprintln(w, "progress: scanning archive for changed documents...")
		return
	}
	pct := 0.0
	if total > 0 {
		pct = float64(done) / float64(total) * 100
	}
	fmt.Fprintf(w, "progress: %d/%d chunks (%.1f%%)\n", done, total, pct)
}

// printBuildSummary writes the final build summary line (and, when the
// build auto-activated its generation, the activation line) for either
// build path.
func printBuildSummary(w io.Writer, result vector.BuildResult) {
	if result.Repair.Scanned {
		fmt.Fprintf(w, "Repair targets: %d documents (%d chunks invalidated).\n",
			result.Repair.Documents, result.Repair.Chunks)
		if !result.Repair.ScanComplete {
			fmt.Fprintln(w, "Repair scan incomplete.")
		}
		if !result.Repair.RemainingKnown {
			fmt.Fprintf(w, "Repair incomplete: %d failed, remaining unknown.\n",
				result.Repair.Failed)
		} else if result.Repair.Failed > 0 || result.Repair.Remaining > 0 {
			fmt.Fprintf(w, "Repair incomplete: %d failed, %d remaining.\n",
				result.Repair.Failed, result.Repair.Remaining)
		}
	}
	fmt.Fprintf(w, "Embedded %d documents (%d chunks), skipped %d, stale %d\n",
		result.Fill.Documents, result.Fill.Chunks, result.Fill.Skipped, result.Fill.Stale)
	if result.Activated {
		fmt.Fprintln(w, "Generation activated.")
	}
}

// runEmbeddingsList loads config, gates on [vector] enabled, resolves the
// requested store, lists every generation via the daemon or directly, and
// renders it as a table or JSON. Generation IDs are only unique within a
// store, so every entry is stamped with the resolved store's name before
// display, including entries fetched from the daemon (which does not send
// one because the selected store is already explicit in the request).
func runEmbeddingsList(ctx context.Context, out io.Writer, jsonOutput bool, store string) error {
	cfg, err := daemonctl.LoadDaemonClientConfig(config.ScopeVector)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	if _, active := activeEmbeddingsDaemon(ctx, cfg); !active {
		if err := RequireVectorEnabled(cfg); err != nil {
			return err
		}
	}
	spec, err := vectorStoreSpec(store)
	if err != nil {
		return err
	}

	var gens []vector.GenerationInfo
	if runtimestate.IsLocalDaemonActive(ctx, cfg.DataDir, cfg.AuthToken) {
		client, err := resolveEmbeddingsDaemonClient(ctx, cfg)
		if err != nil {
			return err
		}
		client.store = daemonEmbeddingStore(spec.Name)
		gens, err = client.generations(ctx, !jsonOutput)
		if err != nil {
			return err
		}
	} else {
		gens, err = directListGenerations(ctx, cfg, spec, !jsonOutput)
		if err != nil {
			return err
		}
	}
	for i := range gens {
		gens[i].Store = spec.Name
	}

	if jsonOutput {
		if gens == nil {
			gens = []vector.GenerationInfo{}
		}
		return json.MarshalEncode(jsontext.NewEncoder(out), struct {
			Generations []vector.GenerationInfo `json:"generations"`
		}{gens})

	}
	PrintGenerationsTable(out, gens)
	return nil
}

// directListGenerations opens vectors.db read-only and lists spec's
// generations, or returns an empty list without error when the index has
// never been built.
func directListGenerations(
	ctx context.Context, cfg config.Config, spec vector.IndexSpec, omitEndpoint bool,
) ([]vector.GenerationInfo, error) {
	path := cfg.Vector.ResolvedDBPath(cfg.DataDir)
	exists, err := vector.StoreExists(ctx, path, spec)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	ix, err := vector.OpenSpec(ctx, path, spec, true, cfg.Vector.Embeddings.MaxInputChars)
	if err != nil {
		return nil, fmt.Errorf("opening vectors.db: %w", err)
	}
	defer ix.Close()
	if omitEndpoint {
		return ix.Generations(ctx)
	}
	var database *archivedb.DB
	if spec.Name == vector.RecallIndexSpec().Name {
		database, err = daemonctl.OpenReadOnlyDB(ctx, cfg)
		if err != nil {
			return ix.Generations(ctx)
		}
		defer database.Close()
	}
	var endpoint func(context.Context) (string, error)
	if encoder, encoderErr := NewVectorQueryEncoder(cfg.Vector.Embeddings, ""); encoderErr == nil {
		endpoint = encoder.Endpoint
	}
	manager := embeddingManager(ix, database, vector.EncoderSet{}, cfg, spec.Name, endpoint)
	defer manager.Shutdown()
	return manager.Generations(ctx)
}

// PrintGenerationsTable renders gens as the `embeddings list`
// table, truncating each fingerprint to fingerprintDisplayLen characters.
func PrintGenerationsTable(out io.Writer, gens []vector.GenerationInfo) {
	rows := [][]string{{"STORE", "ID", "STATE", "MODEL", "DIM", "EMBEDDED", "MISSING", "FINGERPRINT"}}
	for _, g := range gens {
		rows = append(rows, []string{
			g.Store, strconv.FormatInt(g.ID, 10), g.State, g.Model, strconv.Itoa(g.Dimension),
			strconv.FormatInt(g.Embedded, 10), strconv.FormatInt(g.Missing, 10),
			truncateFingerprint(g.Fingerprint),
		})
	}
	_ = termtext.WriteTable(out, rows)
}

func truncateFingerprint(fp string) string {
	if len(fp) <= fingerprintDisplayLen {
		return fp
	}
	return fp[:fingerprintDisplayLen]
}

// runEmbeddingsGenerationAction implements both `activate <id>` and
// `retire <id>`: it loads config, gates on [vector] enabled, resolves the
// requested store, and dispatches the requested action to the daemon or
// directly. A 409/refusal error's message is returned verbatim (no extra
// wrapping) so it displays exactly as the manager phrased it.
func runEmbeddingsGenerationAction(
	ctx context.Context, out io.Writer, id int64, force, retire bool, store string,
) error {
	cfg, err := daemonctl.LoadDaemonClientConfig(config.ScopeVector)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	if cfg.HostedRawMode() {
		return config.ErrHostedRawMode
	}
	if _, active := activeEmbeddingsDaemon(ctx, cfg); !active {
		if err := RequireVectorEnabled(cfg); err != nil {
			return err
		}
	}
	spec, err := vectorStoreSpec(store)
	if err != nil {
		return err
	}

	if runtimestate.IsLocalDaemonActive(ctx, cfg.DataDir, cfg.AuthToken) {
		client, err := resolveEmbeddingsDaemonClient(ctx, cfg)
		if err != nil {
			return err
		}
		client.store = daemonEmbeddingStore(spec.Name)
		if retire {
			err = client.retire(ctx, id, force)
		} else {
			err = client.activate(ctx, id, force)
		}
		if err != nil {
			return err
		}
	} else if err := directGenerationAction(ctx, cfg, spec, id, force, retire); err != nil {
		return err
	}

	verb := "activated"
	if retire {
		verb = "retired"
	}
	fmt.Fprintf(out, "Generation %d %s.\n", id, verb)
	return nil
}

// directGenerationAction acquires the vectors write lock and applies the
// activate/retire state change directly against vectors.db, scoped to spec's
// store.
func directGenerationAction(
	ctx context.Context, cfg config.Config, spec vector.IndexSpec, id int64, force, retire bool,
) error {
	lock, err := runtimestate.TryAcquireNamedLock(cfg.DataDir, runtimestate.VectorsWriteLockFile)
	if err != nil {
		return err
	}
	defer lock.Close()

	ix, err := vector.OpenSpec(
		ctx, cfg.Vector.ResolvedDBPath(cfg.DataDir), spec, false, cfg.Vector.Embeddings.MaxInputChars,
	)
	if err != nil {
		return fmt.Errorf("opening vectors.db: %w", err)
	}
	defer ix.Close()

	// Activate/retire never encode, so the manager needs no encoder set.
	m := vector.NewManager(ix, nil, vector.EncoderSet{}, VectorGeneration(cfg.Vector.Embeddings))
	if retire {
		return m.Retire(ctx, id, force)
	}
	return m.Activate(ctx, id, force)
}

// resolveEmbeddingsDaemonClient finds the active local daemon and builds an
// HTTP client for its embeddings API. Callers only reach it after
// IsLocalDaemonActive reported true.
func resolveEmbeddingsDaemonClient(ctx context.Context, cfg config.Config) (embeddingsDaemonClient, error) {
	if err := cfg.ApplyDeploymentAuth(); err != nil {
		return embeddingsDaemonClient{}, fmt.Errorf("loading daemon auth: %w", err)
	}
	rt := runtimestate.FindWritableDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken)
	if rt == nil {
		if _, err := runtimestate.FindIncompatibleWritableDaemonRuntime(ctx,
			cfg.DataDir, cfg.AuthToken,
		); err != nil {
			return embeddingsDaemonClient{}, err
		}
		return embeddingsDaemonClient{}, errNoReachableEmbeddingsDaemon
	}
	return embeddingsDaemonClient{baseURL: daemonctl.URLFromDaemonRuntime(rt), token: cfg.AuthToken}, nil
}

// embeddingsDaemonClient is a small HTTP client for the Task 14 embeddings
// build lifecycle endpoints.
type embeddingsDaemonClient struct {
	baseURL string
	token   string
	store   string
}

func (c embeddingsDaemonClient) pauseBuilds(ctx context.Context, out io.Writer, waiting *bool) (func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	origin, err := url.Parse(c.baseURL)
	if err != nil {
		cancel()
		return nil, err
	}
	origin.Path, origin.RawPath, origin.RawQuery, origin.Fragment = "", "", "", ""
	response, err := apiclient.RawRequest(c.baseURL, embeddingsSwitchDrainHTTPClient, func(api *apiclient.Client) error {
		_, err := api.PostAPIV1EmbeddingsSwitchDrainWithResponse(ctx)
		return err
	}, func(_ context.Context, req *http.Request) error {
		req.Header.Set("Origin", origin.String())
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		return nil
	})
	if err != nil {
		cancel()
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 64*1024))
		_ = response.Body.Close()
		cancel()
		return nil, embeddingResponseError(response.StatusCode, body, readErr)
	}
	closeResponse := func() { cancel(); _ = response.Body.Close() }
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		switch scanner.Text() {
		case "event: waiting":
			if waiting != nil && !*waiting {
				fmt.Fprintln(out, "Waiting for the current embedding build or setup to finish…")
				*waiting = true
			}
		case "event: ready":
			return closeResponse, nil
		case "event: error":
			if scanner.Scan() {
				var message string
				if err := json.Unmarshal([]byte(strings.TrimPrefix(scanner.Text(), "data: ")), &message); err == nil {
					closeResponse()
					return nil, errors.New(message)
				}
			}
		}
	}
	err = scanner.Err()
	closeResponse()
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return nil, err
}

// daemonAPIError carries an embeddings API error response's HTTP status
// alongside its message, so callers can distinguish 409 (conflict/refusal)
// from other failures.
type daemonAPIError struct {
	status  int
	message string
}

func (e *daemonAPIError) Error() string { return e.message }

func setupEmbeddingsBuild(ctx context.Context, out io.Writer, in *bufio.Scanner, cfg config.Config, client embeddingsDaemonClient) error {
	status, err := client.status(ctx)
	if err != nil {
		return err
	}
	setup := status.Setup
	if handled, err := joinActiveSetup(ctx, out, cfg, client, status); handled {
		return err
	}
	if setup == nil || setup.Action != "turn-on" {
		return errors.New("search setup is unavailable")
	}
	action, question := "Turning it on", "Turn on search by meaning?"
	if cfg.Vector.Enabled || setup.Enabled {
		fmt.Fprintln(out, "Search setup is incomplete.")
		action, question = "Finishing setup", "Finish search setup?"
	} else {
		fmt.Fprintln(out, "Search by meaning is off.")
	}
	if setup.Error != "" {
		fmt.Fprintf(out, "Error: %s\n", setup.Error)
		question = "Retry search setup?"
	}
	approved := int64(0)
	if setup.Provider == "built-in" && setup.MissingBytes > 0 {
		approved = setup.MissingBytes
		fmt.Fprintf(out, "%s downloads %d MB once, shared by all Kenn apps.\n", action, downloadMegabytes(approved))
	} else {
		printSetupProvider(out, action, setup, cfg.Vector.Embeddings.Model)
	}
	_, deployment, err := cfg.Vector.Embeddings.Server("")
	if err != nil {
		return err
	}
	ask := setup.Provider == "configured" || (deployment.Endpoint != "" && !config.IsLoopbackOllamaEndpoint(deployment.Endpoint))
	if ask && !cli.ConfirmScanned(in, out, question) {
		return errors.New("search setup declined")
	}
	if err := client.startSetup(ctx, approved); err != nil {
		if status, statusErr := client.status(ctx); statusErr == nil {
			if handled, joinErr := joinActiveSetup(ctx, out, cfg, client, status); handled {
				return joinErr
			}
		}
		return err
	}
	return pollDaemonBuildStatus(ctx, out, client, true)
}

func printSetupProvider(out io.Writer, action string, setup *vector.SetupStatus, model string) {
	if setup.Server != "" {
		fmt.Fprintf(out, "%s uses the shared server at %s.\n", action, setup.Server)
		return
	}
	provider := strings.Replace(setup.Provider, "ollama", "Ollama", 1)
	fmt.Fprintf(out, "%s uses %s with %s.\n", action, provider, model)
}

func joinActiveSetup(ctx context.Context, out io.Writer, cfg config.Config, client embeddingsDaemonClient, status vector.BuildStatus) (bool, error) {
	setup := status.Setup
	if setup != nil && setup.Busy {
		fmt.Fprintln(out, "Search setup is already running.")
		return true, pollDaemonBuildStatus(ctx, out, client, true)
	}
	if setup != nil && setup.Enabled && setup.Action == "" {
		var err error
		cfg, err = daemonctl.LoadDaemonClientConfig(config.ScopeVector)
		if err != nil {
			return true, fmt.Errorf("loading config: %w", err)
		}
		disabled, err := cfg.VectorExplicitlyDisabled()
		if err != nil {
			return true, err
		}
		if disabled {
			return true, errors.New("search by meaning is off in the config; run `agentsview daemon restart` before retrying setup")
		}
		fmt.Fprintln(out, "Search by meaning is on.")
		return true, buildViaDaemon(ctx, out, client, vector.BuildRequest{IncludeAutomated: vector.MessageIndexSpec().NormalizeIncludeAutomated(cfg.Vector.IncludeAutomated)})
	}
	return false, nil
}

func activeEmbeddingsDaemon(ctx context.Context, cfg config.Config) (embeddingsDaemonClient, bool) {
	if cfg.Vector.Enabled || cfg.ArchiveContent.UsageOnly() || !runtimestate.IsLocalDaemonActive(ctx, cfg.DataDir, cfg.AuthToken) {
		return embeddingsDaemonClient{}, false
	}
	disabled, err := cfg.VectorExplicitlyDisabled()
	if err != nil || disabled {
		return embeddingsDaemonClient{}, false
	}
	client, err := resolveEmbeddingsDaemonClient(ctx, cfg)
	if err != nil {
		return client, false
	}
	status, err := client.status(ctx)
	return client, err == nil && status.Setup != nil && status.Setup.Enabled && status.Setup.Action == ""
}

func (c embeddingsDaemonClient) startSetup(ctx context.Context, approved int64) error {
	api, err := apiclient.NewHTTPClient(c.baseURL, c.token, embeddingsDaemonHTTPClient)
	if err != nil {
		return err
	}
	response, err := api.PostAPIV1EmbeddingsSetupWithResponse(ctx, &apiclient.PostAPIV1EmbeddingsSetupRequestOptions{Body: &apiclient.EmbeddingsSetupInputBody{ApprovedBytes: &approved}})
	if response == nil {
		return err
	}
	return embeddingResponseError(response.StatusCode, response.Body, err)
}

func (c embeddingsDaemonClient) startBuild(ctx context.Context, req vector.BuildRequest) error {
	api, err := apiclient.NewHTTPClient(c.baseURL, c.token, embeddingsDaemonHTTPClient)
	if err != nil {
		return err
	}
	response, err := api.PostAPIV1EmbeddingsBuildWithResponse(ctx, &apiclient.PostAPIV1EmbeddingsBuildRequestOptions{Body: &apiclient.EmbeddingsBuildRequest{
		Store: new(req.Store), FullRebuild: new(req.FullRebuild), Backstop: new(req.Backstop), RepairInvalid: new(req.RepairInvalid),
		// Always send the resolved scope, including an explicit false override.
		IncludeAutomated: new(req.IncludeAutomated), Using: new(req.Using),
	}})
	if response == nil {
		return err
	}
	return embeddingResponseError(response.StatusCode, response.Body, err)
}

func (c embeddingsDaemonClient) status(ctx context.Context) (vector.BuildStatus, error) {
	var out vector.BuildStatus
	api, err := apiclient.NewHTTPClient(c.baseURL, c.token, embeddingsDaemonHTTPClient)
	if err != nil {
		return out, err
	}
	query := &apiclient.GetAPIV1EmbeddingsStatusQuery{}
	if c.store != "" {
		query.Store = new(c.store)
	}
	response, err := api.GetAPIV1EmbeddingsStatusWithResponse(ctx, &apiclient.GetAPIV1EmbeddingsStatusRequestOptions{Query: query})
	if response == nil {
		return out, err
	}
	if err := embeddingResponseError(response.StatusCode, response.Body, err); err != nil {
		return out, err
	}
	if len(response.Body) == 0 {
		return out, io.ErrUnexpectedEOF
	}
	return *response.JSON200, nil
}

func (c embeddingsDaemonClient) generations(ctx context.Context, omitEndpoint bool) ([]vector.GenerationInfo, error) {
	api, err := apiclient.NewHTTPClient(c.baseURL, c.token, embeddingsDaemonHTTPClient)
	if err != nil {
		return nil, err
	}
	query := &apiclient.GetAPIV1EmbeddingsGenerationsQuery{}
	if omitEndpoint {
		query.OmitSearchEndpoint = new(true)
	}
	if c.store != "" {
		query.Store = new(c.store)
	}
	response, err := api.GetAPIV1EmbeddingsGenerationsWithResponse(ctx, &apiclient.GetAPIV1EmbeddingsGenerationsRequestOptions{Query: query})
	if response == nil {
		return nil, err
	}
	if err := embeddingResponseError(response.StatusCode, response.Body, err); err != nil {
		return nil, err
	}
	if len(response.Body) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	return response.JSON200.Generations, nil
}

func (c embeddingsDaemonClient) activate(ctx context.Context, id int64, force bool) error {
	api, err := apiclient.NewHTTPClient(c.baseURL, c.token, embeddingsDaemonHTTPClient)
	if err != nil {
		return err
	}
	query := &apiclient.PostAPIV1EmbeddingsGenerationsIDActivateQuery{}
	if c.store != "" {
		query.Store = new(c.store)
	}
	response, err := api.PostAPIV1EmbeddingsGenerationsIDActivateWithResponse(ctx, &apiclient.PostAPIV1EmbeddingsGenerationsIDActivateRequestOptions{
		PathParams: &apiclient.PostAPIV1EmbeddingsGenerationsIDActivatePath{ID: id}, Query: query,
		Body: &apiclient.EmbeddingsGenerationActionRequest{Force: new(force)},
	})
	if response == nil {
		return err
	}
	return embeddingResponseError(response.StatusCode, response.Body, err)
}

func (c embeddingsDaemonClient) retire(ctx context.Context, id int64, force bool) error {
	api, err := apiclient.NewHTTPClient(c.baseURL, c.token, embeddingsDaemonHTTPClient)
	if err != nil {
		return err
	}
	query := &apiclient.PostAPIV1EmbeddingsGenerationsIDRetireQuery{}
	if c.store != "" {
		query.Store = new(c.store)
	}
	response, err := api.PostAPIV1EmbeddingsGenerationsIDRetireWithResponse(ctx, &apiclient.PostAPIV1EmbeddingsGenerationsIDRetireRequestOptions{
		PathParams: &apiclient.PostAPIV1EmbeddingsGenerationsIDRetirePath{ID: id}, Query: query,
		Body: &apiclient.EmbeddingsGenerationActionRequest{Force: new(force)},
	})
	if response == nil {
		return err
	}
	return embeddingResponseError(response.StatusCode, response.Body, err)
}

func daemonEmbeddingStore(name string) string {
	if name == vector.MessageIndexSpec().Name {
		return ""
	}
	return name
}

func embeddingResponseError(status int, body []byte, err error) error {
	if status >= 300 {
		return &daemonAPIError{status: status, message: DaemonErrorMessage(status, body)}
	}
	return err
}

// DaemonErrorMessage extracts the {"error": "..."} message huma's error
// responses carry, falling back to a generic "HTTP <status>: <body>" when
// the body isn't in that shape.
func DaemonErrorMessage(status int, body []byte) string {
	var apiErr struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &apiErr) == nil && apiErr.Error != "" {
		return apiErr.Error
	}
	return fmt.Sprintf("HTTP %d: %s", status, strings.TrimSpace(string(body)))
}
