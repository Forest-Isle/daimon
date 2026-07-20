package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/Forest-Isle/daimon/internal/canary"
	"github.com/Forest-Isle/daimon/internal/config"
	"github.com/Forest-Isle/daimon/internal/dpo"
	"github.com/Forest-Isle/daimon/internal/mind"
	"github.com/spf13/cobra"
)

// dpoGenOptions parameterizes a trajectory-sampling run.
type dpoGenOptions struct {
	trials         int
	timeoutSeconds int
	configPath     string
	devMode        bool
	model          string
	providerName   string
	apiKey         string
	baseURL        string
	taskName       string
	outPath        string
}

func newDPOGenCmd() *cobra.Command {
	var opts dpoGenOptions

	cmd := &cobra.Command{
		Use:   "gen",
		Short: "Generate preference pairs by sampling canary trajectories (costs tokens)",
		Long: "Run the canary golden-task suite for several stochastic trials per " +
			"task against the configured provider, capture each trial's trajectory, " +
			"and pair a passing rollout (chosen) against a failing one (rejected) for " +
			"the same task. Output is JSONL compatible with a trl DPOTrainer.\n\n" +
			"This makes real provider calls and executes tools in a sandbox, so it " +
			"costs tokens. Use --trials to control the sampling budget and --task to " +
			"restrict to one task while testing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDPOGen(cmd.Context(), opts)
		},
	}
	cmd.Flags().IntVar(&opts.trials, "trials", 4, "stochastic trials per task (sampling budget)")
	cmd.Flags().IntVar(&opts.timeoutSeconds, "timeout", 300, "per-trial timeout in seconds")
	cmd.Flags().StringVarP(&opts.configPath, "config", "c", "", "path to config file (auto-discovered if empty)")
	cmd.Flags().BoolVar(&opts.devMode, "dev", false, "use configs/daimon.yaml in dev mode")
	cmd.Flags().StringVar(&opts.model, "model", "", "model override (default: config llm.model)")
	cmd.Flags().StringVar(&opts.providerName, "provider-name", "", "provider override (default: config llm.provider)")
	cmd.Flags().StringVar(&opts.apiKey, "api-key", "", "API key override (default: config llm.api_key)")
	cmd.Flags().StringVar(&opts.baseURL, "base-url", "", "base URL override (default: config llm.base_url)")
	cmd.Flags().StringVar(&opts.taskName, "task", "", "restrict to the named canary task")
	cmd.Flags().StringVar(&opts.outPath, "out", "", "write preference JSONL to path (default: stdout)")
	return cmd
}

func runDPOGen(ctx context.Context, opts dpoGenOptions) error {
	tasks, err := loadCanaryTasks("")
	if err != nil {
		return err
	}
	tasks, err = filterCanaryTasks(tasks, opts.taskName)
	if err != nil {
		return err
	}

	cfg, err := resolveGenLLMConfig(opts)
	if err != nil {
		return err
	}

	// A synchronous bus: the production async bus would let RunTask return before
	// a trial's events land, and would scramble their order (see dpo.NewSyncBus).
	bus := dpo.NewSyncBus()
	rec := dpo.NewRecorder()
	sub := rec.Subscribe(bus)
	if sub != nil {
		defer sub.Unsubscribe()
	}

	runner := canary.Runner{
		Provider:     mind.NewProviderFromConfig(cfg),
		Model:        cfg.Model,
		ProviderName: cfg.Provider,
		MaxTokens:    cfg.MaxTokens,
		Trials:       opts.trials,
		TrialTimeout: time.Duration(opts.timeoutSeconds) * time.Second,
		EventBus:     bus,
	}

	trajectories, err := sampleTrajectories(ctx, &runner, rec, tasks)
	if err != nil {
		return err
	}
	// Trials can "complete" with an empty trajectory when the model was never
	// reached (bad credentials, provider down). That is a failed run, not a
	// legitimate zero-pair one (all trials sharing an outcome), so reject it
	// instead of writing an empty file and exiting 0.
	if !anyExchangesCaptured(trajectories) {
		return fmt.Errorf("dpo gen: no model output captured across %d trial(s); check provider and credentials", len(trajectories))
	}
	return writeGenPairs(dpo.TrajectoryPairs(trajectories), len(trajectories), opts.outPath)
}

// anyExchangesCaptured reports whether at least one trajectory recorded a
// provider exchange — i.e. the model was actually reached.
func anyExchangesCaptured(trajectories []dpo.Trajectory) bool {
	for _, t := range trajectories {
		if len(t.Exchanges) > 0 {
			return true
		}
	}
	return false
}

// resolveGenLLMConfig loads the LLM config and applies command-line overrides so
// a provider (e.g. DeepSeek) can be pointed at without editing the config file.
func resolveGenLLMConfig(opts dpoGenOptions) (config.LLMConfig, error) {
	resolvedPath, err := config.FindConfigPath(opts.configPath, opts.devMode)
	if err != nil {
		return config.LLMConfig{}, fmt.Errorf("find config: %w", err)
	}
	cfg, err := config.Load(resolvedPath)
	if err != nil {
		return config.LLMConfig{}, fmt.Errorf("load config: %w", err)
	}
	llm := cfg.LLM
	if opts.model != "" {
		llm.Model = opts.model
	}
	if opts.providerName != "" {
		llm.Provider = opts.providerName
	}
	if opts.apiKey != "" {
		llm.APIKey = opts.apiKey
	}
	if opts.baseURL != "" {
		llm.BaseURL = opts.baseURL
	}
	// Re-validate after merging overrides: config.Load validated the file, but
	// --provider-name could introduce a value NewProviderFromConfig would
	// silently treat as Claude. Reject anything outside the known set (kept in
	// sync with the config validator). The key is guaranteed non-empty by
	// config.Load and overrides only ever set a non-empty key.
	switch llm.Provider {
	case "openai", "openai-compatible", "claude":
	default:
		return config.LLMConfig{}, fmt.Errorf("dpo gen: unknown provider %q (want openai-compatible/openai/claude)", llm.Provider)
	}
	return llm, nil
}

// sampleTrajectories runs every task for its trials, tagging each captured
// trajectory with the task name and whether the trial passed its checks.
func sampleTrajectories(ctx context.Context, runner *canary.Runner, rec *dpo.Recorder, tasks []canary.Task) ([]dpo.Trajectory, error) {
	var trajectories []dpo.Trajectory
	var errored []string
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return trajectories, err
		}
		result, err := runner.RunTask(ctx, task)
		// RunTask returns the trials it completed even on error, so harvest them
		// before deciding what to do with the error — they are already paid for.
		trajectories = append(trajectories, collectTrajectories(task.Name, result, rec)...)
		if err != nil {
			if ctx.Err() != nil {
				return trajectories, ctx.Err() // cancelled: stop, keep what we have
			}
			fmt.Fprintf(os.Stderr, "task %-24s ERROR: %v\n", task.Name, err)
			errored = append(errored, task.Name)
			continue
		}
		fmt.Fprintf(os.Stderr, "task %-24s %d/%d trials passed\n", task.Name, result.Passes, result.Trials)
	}
	if len(errored) > 0 {
		fmt.Fprintf(os.Stderr, "warning: %d task(s) skipped after errors: %v\n", len(errored), errored)
		// Every task failing with zero salvaged trajectories is a failed run, not
		// an empty-but-successful one.
		if len(trajectories) == 0 {
			return nil, fmt.Errorf("dpo gen: all %d task(s) errored, no trajectories collected", len(errored))
		}
	}
	return trajectories, nil
}

// collectTrajectories turns a task result's completed trials into tagged
// trajectories, pulling each trial's captured exchanges from the recorder.
func collectTrajectories(taskName string, result canary.TaskResult, rec *dpo.Recorder) []dpo.Trajectory {
	out := make([]dpo.Trajectory, 0, len(result.Results))
	for _, trial := range result.Results {
		out = append(out, dpo.Trajectory{
			Task: taskName, SessionID: trial.SessionID,
			Exchanges: rec.Trajectory(trial.SessionID), Passed: trial.Passed,
			TrainingExcluded: rec.TrainingExcluded(trial.SessionID),
		})
	}
	return out
}

func writeGenPairs(pairs []dpo.Pair, trajectoryCount int, outPath string) error {
	out, closeOut, err := openExportSink(outPath)
	if err != nil {
		return err
	}
	written, writeErr := dpo.WriteJSONL(out, pairs)
	closeErr := closeOut()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return fmt.Errorf("close output: %w", closeErr)
	}
	fmt.Fprintf(os.Stderr, "generated %d pairs from %d trajectories\n", written, trajectoryCount)
	return nil
}
