package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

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
		newMemoryBenchCmd(),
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
				memoryDir = strings.TrimSpace(cfg.Memory.StorageDir)
			}
			if memoryDir == "" {
				memoryDir = filepath.Join(appdir.BaseDir(), "memory")
			} else if strings.HasPrefix(memoryDir, "~/") {
				memoryDir = filepath.Join(filepath.Dir(appdir.BaseDir()), memoryDir[2:])
			}

			worldStore := world.NewStore(db.DB)
			if err := configureWorldSecrets(ctx, worldStore); err != nil {
				return err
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
			return nil
		},
	}

	cmd.Flags().StringVarP(&configPath, "config", "c", "", "config file")
	cmd.Flags().StringVar(&sourceDir, "source", "", "legacy Markdown memory directory")

	return cmd
}

func configureWorldSecrets(ctx context.Context, worldStore *world.Store) error {
	provider, err := world.OpenFileSecretKeyProvider(filepath.Join(appdir.BaseDir(), "world", "memory.key"))
	if err != nil {
		return fmt.Errorf("open memory secret key: %w", err)
	}
	if _, err := worldStore.ConfigureSecretStorage(ctx, provider); err != nil {
		return fmt.Errorf("configure memory secret storage: %w", err)
	}
	return nil
}
