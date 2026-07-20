package main

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/Forest-Isle/daimon/internal/appdir"
	"github.com/Forest-Isle/daimon/internal/config"
	"github.com/Forest-Isle/daimon/internal/embedding"
	"github.com/Forest-Isle/daimon/internal/mcp"
	"github.com/Forest-Isle/daimon/internal/skill"
	"github.com/Forest-Isle/daimon/internal/store"
	"github.com/Forest-Isle/daimon/internal/world"
	"github.com/spf13/cobra"
)

func newMCPCmd() *cobra.Command {
	var (
		configPath string
		httpAddr   string
	)

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "MCP server commands",
	}

	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Start Daimon as an MCP server (stdio or HTTP)",
		RunE: func(cmd *cobra.Command, args []string) error {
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

			worldStore := world.NewStore(db.DB)
			if err := configureWorldSecrets(cmd.Context(), worldStore); err != nil {
				return err
			}
			if cfg.Memory.SemanticRetrieval {
				if provider := mcpEmbeddingProvider(cfg); provider != nil {
					worldStore.SetEmbedder(provider)
				}
			}
			storageDir := cfg.Memory.StorageDir
			if storageDir == "" {
				storageDir = filepath.Join(appdir.BaseDir(), "memory")
			} else if strings.HasPrefix(storageDir, "~/") {
				storageDir = filepath.Join(filepath.Dir(appdir.BaseDir()), storageDir[2:])
			}
			if report, err := worldStore.ImportLegacyDirectory(cmd.Context(), storageDir); err != nil {
				slog.Warn("mcp server: import legacy memory failed", "dir", storageDir, "err", err)
			} else if len(report.Failed) > 0 {
				slog.Warn("mcp server: some legacy memories were not imported", "failed", len(report.Failed))
			}

			skillMgr := skill.New()
			if err := skillMgr.LoadBuiltin(); err != nil {
				slog.Error("skill: load builtin skills failed", "err", err)
			}
			skillsDir := filepath.Join(appdir.BaseDir(), "skills")
			if err := skillMgr.LoadDir(skillsDir); err != nil {
				slog.Warn("skill: load skills dir failed", "dir", skillsDir, "err", err)
			}

			srv := mcp.NewServer()
			mcp.RegisterDefaultTools(srv, mcp.ServerDeps{WorldStore: worldStore, SkillMgr: skillMgr})

			ctx := context.Background()

			if httpAddr != "" {
				slog.Info("starting MCP server (HTTP)", "addr", httpAddr)
				return srv.ServeHTTP(ctx, httpAddr)
			}

			slog.Info("starting MCP server (stdio)")
			return srv.ServeStdio(ctx)
		},
	}
	serveCmd.Flags().StringVarP(&configPath, "config", "c", "", "path to config file")
	serveCmd.Flags().StringVar(&httpAddr, "http", "", "HTTP address (e.g., :8089); if empty, uses stdio")

	cmd.AddCommand(serveCmd)
	return cmd
}

func mcpEmbeddingProvider(cfg *config.Config) embedding.Provider {
	if key := strings.TrimSpace(cfg.Memory.OpenAIAPIKey); key != "" && !strings.HasPrefix(key, "${") {
		return embedding.NewCachedProvider(embedding.NewOpenAIProviderWithURL(
			key, cfg.Memory.EmbeddingModel, cfg.Memory.EmbeddingBaseURL))
	}
	if cfg.Memory.LocalEmbedding.Enabled {
		provider, _ := embedding.StartLocal(embedding.LocalOptions{
			Engine: cfg.Memory.LocalEmbedding.Engine, Model: cfg.Memory.LocalEmbedding.Model,
			Host: cfg.Memory.LocalEmbedding.Host, AutoPull: cfg.Memory.LocalEmbedding.AutoPull,
		})
		return provider
	}
	return nil
}
