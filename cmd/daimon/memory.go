package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Forest-Isle/daimon/internal/appdir"
	"github.com/Forest-Isle/daimon/internal/config"
	"github.com/Forest-Isle/daimon/internal/store"
	"github.com/Forest-Isle/daimon/internal/world"
	"github.com/spf13/cobra"
)

// newMemoryCmd builds the `daimon memory` subcommand group.
func newMemoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Manage Daimon memory storage",
	}
	cmd.AddCommand(
		newMemoryMigrateLegacyCmd(),
		newMemoryMigrateSQLiteCmd(),
		newMemoryRebuildIndexCmd(),
		newMemoryVerifyCmd(),
		newMemoryBenchCmd(),
		newMemoryEvalCmd(),
		newMemoryStatusCmd(),
		newMemoryTraceCmd(),
		newMemoryVectorRebuildCmd(),
		newMemoryGCCmd(),
		newMemoryCandidatesCmd(),
		newMemoryCandidateDecisionCmd(true),
		newMemoryCandidateDecisionCmd(false),
		newMemoryConflictsCmd(),
		newMemoryResolveCmd(),
	)
	return cmd
}

func newMemoryMigrateLegacyCmd() *cobra.Command {
	var configPath, sourceDir string

	cmd := &cobra.Command{
		Use:   "migrate-legacy",
		Short: "Import legacy Markdown memories into the canonical World store",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			resolvedPath, err := config.FindConfigPath(configPath, false)
			if err != nil {
				return err
			}
			cfg, err := config.Load(resolvedPath)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}

			db, err := store.Open(cfg.Store.Path)
			if err != nil {
				return fmt.Errorf("open database: %w", err)
			}
			defer func() { _ = db.Close() }()

			memoryDir := strings.TrimSpace(sourceDir)
			if memoryDir == "" {
				memoryDir = strings.TrimSpace(cfg.Memory.LegacyStorageDir)
			}
			if memoryDir == "" {
				return fmt.Errorf("legacy memory source is required: set memory.legacy_storage_dir or pass --source")
			} else if strings.HasPrefix(memoryDir, "~/") {
				memoryDir = filepath.Join(filepath.Dir(appdir.BaseDir()), memoryDir[2:])
			}

			worldStore := world.NewStore(db.DB)
			if err := configureWorldSecrets(ctx, worldStore); err != nil {
				return err
			}
			if err := worldStore.ConfigureMemoryFileStorage(ctx, cfg.Memory.StorageDir, string(cfg.Memory.StorageType)); err != nil {
				return fmt.Errorf("configure memory storage: %w", err)
			}
			report, err := worldStore.ImportLegacyDirectory(ctx, memoryDir)
			if err != nil {
				return fmt.Errorf("import legacy memory: %w", err)
			}
			for _, failure := range report.Failed {
				fmt.Fprintf(cmd.ErrOrStderr(), "failed: %s: %v\n", failure.Path, failure.Err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Legacy memory import complete: imported=%d skipped=%d failed=%d source=%s\n",
				report.Imported, report.Skipped, len(report.Failed), memoryDir)
			if len(report.Failed) > 0 {
				return fmt.Errorf("%d legacy memory file(s) could not be imported", len(report.Failed))
			}
			if _, err := worldStore.ApplyMemoryFileOutbox(ctx, ""); err != nil {
				return fmt.Errorf("project imported memories to files: %w", err)
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&configPath, "config", "c", "", "config file")
	cmd.Flags().StringVar(&sourceDir, "source", "", "legacy Markdown memory directory")

	return cmd
}

func newMemoryStatusCmd() *cobra.Command {
	var configPath string
	var devMode bool
	var stateLimit int
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Inspect memory storage, recall traces, vector index, and maintenance cursors",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, db, worldStore, err := openMemoryCommandStore(configPath, devMode)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			return writeMemoryStatus(world.WithMaintenanceAccess(cmd.Context()), cmd, worldStore, stateLimit)
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "config file")
	cmd.Flags().BoolVar(&devMode, "dev", false, "use configs/daimon.yaml in dev mode")
	cmd.Flags().IntVar(&stateLimit, "maintenance-limit", 500, "maximum maintenance states to show")
	return cmd
}

func writeMemoryStatus(ctx context.Context, cmd *cobra.Command, worldStore *world.Store, stateLimit int) error {
	storageReport, err := worldStore.MemoryStorageReport(ctx)
	if err != nil {
		return fmt.Errorf("read memory storage status: %w", err)
	}
	vectorHealth, err := worldStore.VectorIndexHealth(ctx)
	if err != nil {
		return fmt.Errorf("read vector index status: %w", err)
	}
	traceReport, err := worldStore.RecallTraceStorageReport(ctx, time.Time{})
	if err != nil {
		return fmt.Errorf("read recall trace status: %w", err)
	}
	states, err := worldStore.ListMaintenanceJobStates(ctx, stateLimit)
	if err != nil {
		return fmt.Errorf("read maintenance status: %w", err)
	}

	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "Memory storage")
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "TOTAL\tACTIVE\tFORGOTTEN\tSUPERSEDED\tHOT\tWARM\tPUBLIC\tPRIVATE\tSECRET\tCANDIDATES\tDB BYTES")
	_, _ = fmt.Fprintf(w, "%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\n",
		storageReport.Total, storageReport.Active, storageReport.Forgotten,
		storageReport.Superseded, storageReport.Hot, storageReport.Warm,
		storageReport.Public, storageReport.Private, storageReport.Secret,
		storageReport.CandidateCount, storageReport.DatabaseBytes)
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush storage status: %w", err)
	}
	fileStatus, err := worldStore.GetMemoryFileStatus(ctx)
	if err != nil {
		return fmt.Errorf("read file memory status: %w", err)
	}
	fmt.Fprintln(out, "\nFile memory")
	fmt.Fprintf(out, "backend=%s root=%s files=%d bytes=%d projections=%d outbox_pending=%d processing=%d failed=%d conflicts=%d applied=%d\n",
		fileStatus.StorageType, emptyDash(fileStatus.Root), fileStatus.Files, fileStatus.Bytes,
		fileStatus.Projections, fileStatus.Pending, fileStatus.Processing, fileStatus.Failed,
		fileStatus.Conflicts, fileStatus.Applied)

	fmt.Fprintln(out, "\nVector index")
	if vectorHealth.ActiveGeneration == nil {
		fmt.Fprintf(out, "backend=%s active=none building=%d failed=%d retired=%d entries=%d\n",
			vectorHealth.Backend, vectorHealth.Building, vectorHealth.Failed,
			vectorHealth.Retired, vectorHealth.EntryCount)
	} else {
		active := vectorHealth.ActiveGeneration
		fmt.Fprintf(out, "backend=%s generation=%s model=%s dimension=%d entries=%d built_through_seq=%d building=%d failed=%d retired=%d\n",
			vectorHealth.Backend, active.ID, active.Model, active.Dimension,
			vectorHealth.EntryCount, active.BuiltThroughSeq, vectorHealth.Building,
			vectorHealth.Failed, vectorHealth.Retired)
	}

	fmt.Fprintln(out, "\nRecall traces")
	fmt.Fprintf(out, "total=%d active=%d expired=%d items=%d feedback=%d ttl=%s\n",
		traceReport.Total, traceReport.Total-traceReport.Expired, traceReport.Expired,
		traceReport.Items, traceReport.Feedback, world.RecallTraceTTL)

	fmt.Fprintln(out, "\nMaintenance")
	if len(states) == 0 {
		fmt.Fprintln(out, "No persisted maintenance state.")
		return nil
	}
	mw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(mw, "JOB\tPARTITION\tCURSOR\tSOURCE REV\tFAILURES\tLAST SUCCESS\tNEXT RUN\tLEASE OWNER\tLAST ERROR")
	for _, state := range states {
		_, _ = fmt.Fprintf(mw, "%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\n",
			state.JobName, displayMaintenancePartition(state.PartitionKey), state.Cursor,
			state.SourceRevision, state.ConsecutiveFailures, emptyDash(state.LastSuccessAt),
			emptyDash(state.NextRunAt), emptyDash(state.LeaseOwner), emptyDash(state.LastError))
	}
	if err := mw.Flush(); err != nil {
		return fmt.Errorf("flush maintenance status: %w", err)
	}
	return nil
}

func newMemoryVectorRebuildCmd() *cobra.Command {
	var configPath, model string
	var devMode bool
	var dimension int
	cmd := &cobra.Command{
		Use:   "vector-rebuild",
		Short: "Rebuild and atomically activate the exact vector index",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, db, worldStore, err := openMemoryCommandStore(configPath, devMode)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			ctx := world.WithMaintenanceAccess(cmd.Context())
			health, err := worldStore.VectorIndexHealth(ctx)
			if err != nil {
				return fmt.Errorf("read vector index status: %w", err)
			}
			if strings.TrimSpace(model) == "" {
				if health.ActiveGeneration != nil {
					model = health.ActiveGeneration.Model
				} else {
					model = cfg.Memory.EmbeddingModel
				}
			}
			if dimension <= 0 && health.ActiveGeneration != nil {
				dimension = health.ActiveGeneration.Dimension
			}
			if strings.TrimSpace(model) == "" || dimension <= 0 {
				return fmt.Errorf("vector rebuild requires --model and --dimension when no active generation supplies them")
			}
			generation, err := worldStore.RebuildVectorIndex(ctx, model, dimension)
			if err != nil {
				return fmt.Errorf("rebuild vector index: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(),
				"Vector index rebuilt: generation=%s backend=%s model=%s dimension=%d entries=%d built_through_seq=%d\n",
				generation.ID, generation.Backend, generation.Model, generation.Dimension,
				generation.IndexedCount, generation.BuiltThroughSeq)
			return nil
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "config file")
	cmd.Flags().BoolVar(&devMode, "dev", false, "use configs/daimon.yaml in dev mode")
	cmd.Flags().StringVar(&model, "model", "", "embedding model (defaults to active generation or config)")
	cmd.Flags().IntVar(&dimension, "dimension", 0, "embedding dimension (defaults to active generation)")
	return cmd
}

func newMemoryGCCmd() *cobra.Command {
	var configPath string
	var devMode, apply bool
	var graceDays, maxActive, limit int
	cmd := &cobra.Command{
		Use:   "gc",
		Short: "Plan memory retention and optionally apply lifecycle actions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, db, worldStore, err := openMemoryCommandStore(configPath, devMode)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			report, err := worldStore.RunMemoryGC(world.WithMaintenanceAccess(cmd.Context()), world.MemoryGCOptions{
				GracePeriod:           time.Duration(graceDays) * 24 * time.Hour,
				MaxActivePerOwnerKind: maxActive, Limit: limit, DryRun: !apply,
			})
			if err != nil {
				return fmt.Errorf("run memory GC: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Memory GC: dry_run=%t actions=%d forgotten=%d purged=%d expired_candidates=%d\n",
				report.DryRun, len(report.Actions), report.Forgotten, report.Purged,
				report.ExpiredCandidates)
			for _, action := range report.Actions {
				fmt.Fprintf(cmd.OutOrStdout(), "- %s %s owner=%s revision=%d reason=%s\n",
					action.Action, action.MemoryID, displayOwner(action.Owner),
					action.ExpectedRevision, action.Reason)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "config file")
	cmd.Flags().BoolVar(&devMode, "dev", false, "use configs/daimon.yaml in dev mode")
	cmd.Flags().BoolVar(&apply, "apply", false, "apply actions; the default is a dry run")
	cmd.Flags().IntVar(&graceDays, "grace-days", 30, "days before forgotten/superseded memory may be purged")
	cmd.Flags().IntVar(&maxActive, "max-active-per-owner-kind", 10000, "active-memory quota per owner and kind")
	cmd.Flags().IntVar(&limit, "limit", 1000, "maximum lifecycle actions")
	return cmd
}

type memoryReviewFlags struct {
	configPath    string
	userID        string
	sessionID     string
	devMode       bool
	includeSecret bool
	limit         int
}

func (f *memoryReviewFlags) bind(cmd *cobra.Command, withLimit bool) {
	cmd.Flags().StringVarP(&f.configPath, "config", "c", "", "config file")
	cmd.Flags().BoolVar(&f.devMode, "dev", false, "use configs/daimon.yaml in dev mode")
	cmd.Flags().StringVar(&f.userID, "user", "", "owner user id")
	cmd.Flags().StringVar(&f.sessionID, "session", "", "owner session id")
	cmd.Flags().BoolVar(&f.includeSecret, "include-secret", false,
		"decrypt secret rows (requires --user)")
	if withLimit {
		cmd.Flags().IntVar(&f.limit, "limit", 50, "maximum rows to show")
	}
}

func newMemoryCandidatesCmd() *cobra.Command {
	var flags memoryReviewFlags
	cmd := &cobra.Command{
		Use:   "candidates",
		Short: "List pending governed memory candidates",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, worldStore, ctx, err := openMemoryReviewStore(cmd.Context(), flags)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			candidates, err := worldStore.ListMemoryCandidates(ctx, world.CandidatePending,
				world.MemoryOwner{UserID: flags.userID, SessionID: flags.sessionID}, flags.limit)
			if err != nil {
				return fmt.Errorf("list memory candidates: %w", err)
			}
			if len(candidates) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No pending memory candidates.")
				return nil
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "ID\tOWNER\tSENSITIVITY\tKIND\tCONTENT\tREASONS")
			for _, candidate := range candidates {
				content := strings.TrimSpace(candidate.Record.Title + " " + candidate.Record.Content)
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
					candidate.ID, displayOwner(world.Owner{Scope: candidate.Record.Scope,
						UserID: candidate.Record.UserID, SessionID: candidate.Record.SessionID}),
					candidate.Record.Sensitivity, candidate.Record.Kind, compactCLI(content, 180),
					strings.Join(candidate.ReasonCodes, ","))
			}
			return w.Flush()
		},
	}
	flags.bind(cmd, true)
	return cmd
}

func newMemoryCandidateDecisionCmd(accept bool) *cobra.Command {
	var flags memoryReviewFlags
	name, verb, short := "reject-candidate", "rejected", "Reject a pending memory candidate"
	if accept {
		name, verb, short = "accept-candidate", "accepted", "Accept a pending memory candidate"
	}
	cmd := &cobra.Command{
		Use:   name + " <candidate-id>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, worldStore, ctx, err := openMemoryReviewStore(cmd.Context(), flags)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			memoryID, err := worldStore.DecideMemoryCandidate(ctx, args[0], accept)
			if err != nil {
				return fmt.Errorf("decide memory candidate: %w", err)
			}
			if memoryID == "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Memory candidate %s.\n", verb)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "Memory candidate %s: memory=%s\n", verb, memoryID)
			}
			return nil
		},
	}
	flags.bind(cmd, false)
	return cmd
}

func newMemoryConflictsCmd() *cobra.Command {
	var flags memoryReviewFlags
	cmd := &cobra.Command{
		Use:   "conflicts",
		Short: "List memory relations that need human review",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, worldStore, ctx, err := openMemoryReviewStore(cmd.Context(), flags)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			relations, err := worldStore.ListMemoryRelations(ctx, "", "needs_review", flags.limit)
			if err != nil {
				return fmt.Errorf("list memory conflicts: %w", err)
			}
			if len(relations) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No memory conflicts need review.")
				return nil
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "ID\tTYPE\tLEFT (NEW)\tRIGHT (EXISTING)\tREASON")
			for _, relation := range relations {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", relation.ID,
					relation.RelationType, relation.LeftMemoryID, relation.RightMemoryID,
					compactCLI(relation.Reason, 120))
			}
			return w.Flush()
		},
	}
	flags.bind(cmd, true)
	return cmd
}

func newMemoryResolveCmd() *cobra.Command {
	var flags memoryReviewFlags
	var reason string
	cmd := &cobra.Command{
		Use:   "resolve <relation-id> <left|right|keep-both>",
		Short: "Resolve a reviewed memory conflict",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, worldStore, ctx, err := openMemoryReviewStore(cmd.Context(), flags)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			relation, err := worldStore.GetMemoryRelation(ctx, args[0])
			if err != nil {
				return fmt.Errorf("read memory conflict: %w", err)
			}
			choice := strings.ToLower(strings.TrimSpace(args[1]))
			accept := choice != "keep-both"
			canonicalID := ""
			switch choice {
			case "left":
				canonicalID = relation.LeftMemoryID
			case "right":
				canonicalID = relation.RightMemoryID
			case "keep-both":
			default:
				return fmt.Errorf("choice must be left, right, or keep-both")
			}
			if strings.TrimSpace(reason) == "" {
				reason = "resolved by local memory CLI"
			}
			if err := worldStore.ResolveMemoryRelation(ctx, relation.ID, accept, canonicalID, reason); err != nil {
				return fmt.Errorf("resolve memory conflict: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Memory conflict resolved: relation=%s choice=%s\n",
				relation.ID, choice)
			return nil
		},
	}
	flags.bind(cmd, false)
	cmd.Flags().StringVar(&reason, "reason", "", "audit reason")
	return cmd
}

func openMemoryReviewStore(ctx context.Context, flags memoryReviewFlags) (*store.DB, *world.Store, context.Context, error) {
	_, db, worldStore, err := openMemoryCommandStore(flags.configPath, flags.devMode)
	if err != nil {
		return nil, nil, nil, err
	}
	if flags.includeSecret && strings.TrimSpace(flags.userID) == "" {
		_ = db.Close()
		return nil, nil, nil, fmt.Errorf("--include-secret requires --user")
	}
	if strings.TrimSpace(flags.userID) == "" && strings.TrimSpace(flags.sessionID) == "" {
		return db, worldStore, world.WithMaintenanceAccess(ctx), nil
	}
	access := world.DataAccess{
		Principal: world.Principal{UserID: flags.userID, SessionID: flags.sessionID},
		Use:       world.UseToolSearch, IncludeSecret: flags.includeSecret,
	}
	return db, worldStore, world.WithDataAccess(ctx, access), nil
}

func compactCLI(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	if len([]rune(value)) <= limit {
		return value
	}
	return string([]rune(value)[:limit]) + "…"
}

func openMemoryCommandStore(configPath string, devMode bool) (*config.Config, *store.DB, *world.Store, error) {
	resolvedPath, err := config.FindConfigPath(configPath, devMode)
	if err != nil {
		return nil, nil, nil, err
	}
	cfg, err := config.Load(resolvedPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("load config: %w", err)
	}
	db, err := store.Open(cfg.Store.Path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open database: %w", err)
	}
	worldStore := world.NewStore(db.DB)
	ctx := world.WithMaintenanceAccess(context.Background())
	if err := configureWorldSecrets(ctx, worldStore); err != nil {
		_ = db.Close()
		return nil, nil, nil, err
	}
	if err := worldStore.ConfigureMemoryFileStorage(ctx, cfg.Memory.StorageDir, string(cfg.Memory.StorageType)); err != nil {
		_ = db.Close()
		return nil, nil, nil, fmt.Errorf("configure memory storage: %w", err)
	}
	return cfg, db, worldStore, nil
}

func displayMaintenancePartition(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return strings.ReplaceAll(value, "\x00", "/")
}

func displayOwner(owner world.Owner) string {
	parts := []string{string(owner.Scope)}
	if owner.UserID != "" {
		parts = append(parts, owner.UserID)
	}
	if owner.SessionID != "" {
		parts = append(parts, owner.SessionID)
	}
	return strings.Join(parts, "/")
}

func emptyDash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}

func configureWorldSecrets(ctx context.Context, worldStore *world.Store) error {
	provider, err := world.OpenConfiguredSecretKeyProvider(filepath.Join(appdir.BaseDir(), "world", "memory.key"))
	if err != nil {
		return fmt.Errorf("open memory secret key: %w", err)
	}
	if _, err := worldStore.ConfigureSecretStorage(ctx, provider); err != nil {
		return fmt.Errorf("configure memory secret storage: %w", err)
	}
	return nil
}
