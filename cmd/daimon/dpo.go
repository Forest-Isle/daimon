package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/Forest-Isle/daimon/internal/appdir"
	"github.com/Forest-Isle/daimon/internal/dpo"
	"github.com/Forest-Isle/daimon/internal/replay"
	"github.com/spf13/cobra"
)

// newDPOCmd builds the `daimon dpo` command group: it turns agent trajectories
// into preference data for offline DPO alignment. The `export` subcommand reads
// recorded replay journals offline; the `gen` subcommand samples fresh
// trajectories by running canary tasks against a provider (it costs tokens).
func newDPOCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dpo",
		Short: "Export agent trajectories as DPO preference data",
	}
	cmd.AddCommand(newDPOExportCmd(), newDPOGenCmd())
	return cmd
}

func newDPOExportCmd() *cobra.Command {
	var replaysDir string
	var outPath string

	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export outcome-based preference pairs from replay journals (offline)",
		Long: "Read the JSONL replay journals under the replays directory and emit " +
			"(prompt, chosen, rejected) preference pairs where a tool-succeeded " +
			"response is preferred over a tool-failed response for the same input " +
			"context. Output is JSONL compatible with a trl DPOTrainer. This never " +
			"re-runs anything or contacts a provider.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDPOExport(replaysDir, outPath)
		},
	}
	cmd.Flags().StringVar(&replaysDir, "replays", "", "replay journals directory (default: <appdir>/replays)")
	cmd.Flags().StringVar(&outPath, "out", "", "write preference JSONL to path (default: stdout)")
	return cmd
}

func runDPOExport(replaysDir, outPath string) error {
	if replaysDir == "" {
		replaysDir = filepath.Join(appdir.BaseDir(), "replays")
	}

	sessions, skipped, err := replay.LoadDir(replaysDir)
	if err != nil {
		return fmt.Errorf("load replays: %w", err)
	}
	pairs := dpo.OutcomePairs(sessions)

	out, closeOut, err := openExportSink(outPath)
	if err != nil {
		return err
	}

	written, writeErr := dpo.WriteJSONL(out, pairs)
	// Close before reporting success: a deferred close would let a failed final
	// flush to disk pass unnoticed and print "exported" on a truncated file.
	closeErr := closeOut()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return fmt.Errorf("close output: %w", closeErr)
	}

	fmt.Fprintf(os.Stderr, "exported %d pairs from %d sessions (%d skipped lines)\n", written, len(sessions), skipped)
	return nil
}

// openExportSink returns the output writer and a close function. An empty path
// writes to stdout, whose close is a no-op that reports no error so the shared
// descriptor stays open.
func openExportSink(outPath string) (*os.File, func() error, error) {
	if outPath == "" {
		return os.Stdout, func() error { return nil }, nil
	}
	f, err := os.Create(outPath)
	if err != nil {
		return nil, nil, fmt.Errorf("create output %s: %w", outPath, err)
	}
	return f, f.Close, nil
}
