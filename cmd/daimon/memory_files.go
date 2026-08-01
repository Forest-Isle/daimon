package main

import (
	"fmt"

	"github.com/Forest-Isle/daimon/internal/config"
	"github.com/Forest-Isle/daimon/internal/world"
	"github.com/spf13/cobra"
)

func newMemoryMigrateSQLiteCmd() *cobra.Command {
	var configPath string
	var devMode bool
	cmd := &cobra.Command{
		Use:   "migrate-sqlite",
		Short: "Export SQLite canonical memories into the configured file store",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, store, err := openMemoryCommandStore(configPath, devMode)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			if cfg.Memory.StorageType != config.MemoryStorageFile {
				return fmt.Errorf("memory.storage_type must be file before migration")
			}
			report, err := store.VerifyMemoryFiles(cmd.Context())
			if err != nil {
				return fmt.Errorf("verify migrated files: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "SQLite memory migration complete: files=%d matched=%d missing=%d mismatched=%d unresolved=%d root=%s\n",
				report.Files, report.MatchedProjections, report.MissingProjections,
				report.HashMismatches, report.UnresolvedOutbox, cfg.Memory.StorageDir)
			if report.MissingProjections != 0 || report.HashMismatches != 0 || report.UnresolvedOutbox != 0 {
				return fmt.Errorf("memory migration verification failed")
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "config file")
	cmd.Flags().BoolVar(&devMode, "dev", false, "use configs/daimon.yaml in dev mode")
	return cmd
}

func newMemoryRebuildIndexCmd() *cobra.Command {
	var configPath string
	var devMode bool
	cmd := &cobra.Command{
		Use:   "rebuild-index",
		Short: "Rebuild SQLite memory search projections from canonical files",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, store, err := openMemoryCommandStore(configPath, devMode)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			if cfg.Memory.StorageType != config.MemoryStorageFile {
				return fmt.Errorf("rebuild-index requires memory.storage_type=file")
			}
			count, err := store.RebuildMemoryFileProjection(world.WithMaintenanceAccess(cmd.Context()))
			if err != nil {
				return fmt.Errorf("rebuild memory index: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Memory index rebuilt from canonical files: projections=%d root=%s\n", count, cfg.Memory.StorageDir)
			return nil
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "config file")
	cmd.Flags().BoolVar(&devMode, "dev", false, "use configs/daimon.yaml in dev mode")
	return cmd
}

func newMemoryVerifyCmd() *cobra.Command {
	var configPath string
	var devMode bool
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify canonical memory files, projections, and pending delivery",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, store, err := openMemoryCommandStore(configPath, devMode)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			if cfg.Memory.StorageType != config.MemoryStorageFile {
				return fmt.Errorf("verify requires memory.storage_type=file")
			}
			report, err := store.VerifyMemoryFiles(cmd.Context())
			if err != nil {
				return fmt.Errorf("verify memory files: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Memory files verified: files=%d matched=%d missing=%d mismatched=%d unresolved=%d\n",
				report.Files, report.MatchedProjections, report.MissingProjections,
				report.HashMismatches, report.UnresolvedOutbox)
			if report.MissingProjections != 0 || report.HashMismatches != 0 || report.UnresolvedOutbox != 0 {
				return fmt.Errorf("memory file verification failed")
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "config file")
	cmd.Flags().BoolVar(&devMode, "dev", false, "use configs/daimon.yaml in dev mode")
	return cmd
}
