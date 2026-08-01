package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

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
		userID     string
		sessionID  string
	)

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "MCP server commands",
	}

	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Start Daimon as an MCP server (stdio or HTTP)",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			memoryOwner, err := normalizeMCPMemoryOwner(userID, sessionID)
			if err != nil {
				return err
			}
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
			if err := configureWorldSecrets(ctx, worldStore); err != nil {
				return err
			}
			stopMemory, err := initializeMCPMemoryStorage(ctx, cfg, worldStore)
			if err != nil {
				return err
			}
			defer stopMemory()
			if cfg.Memory.SemanticRetrieval {
				if provider := mcpEmbeddingProvider(cfg); provider != nil {
					worldStore.SetEmbedder(provider)
				}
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
			mcp.RegisterDefaultTools(srv, mcp.ServerDeps{
				WorldStore: worldStore, MemoryOwner: memoryOwner, SkillMgr: skillMgr,
			})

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
	serveCmd.Flags().StringVar(&userID, "user-id", "", "memory owner user ID (empty exposes global public memory only)")
	serveCmd.Flags().StringVar(&sessionID, "session-id", "", "optional memory owner session ID (requires --user-id)")

	cmd.AddCommand(serveCmd)
	return cmd
}

func initializeMCPMemoryStorage(ctx context.Context, cfg *config.Config, worldStore *world.Store) (func(), error) {
	storageType := cfg.Memory.StorageType
	if storageType == "" {
		storageType = config.MemoryStorageFile
	}
	if strings.TrimSpace(cfg.Memory.StorageDir) == "" {
		cfg.Memory.StorageDir = filepath.Join(appdir.BaseDir(), "memory")
	}
	if err := worldStore.ConfigureMemoryFileStorage(ctx, cfg.Memory.StorageDir, string(storageType)); err != nil {
		return func() {}, fmt.Errorf("configure canonical memory storage: %w", err)
	}
	if legacyDir := strings.TrimSpace(cfg.Memory.LegacyStorageDir); legacyDir != "" {
		report, err := worldStore.ImportLegacyDirectory(ctx, legacyDir)
		if err != nil {
			return func() {}, fmt.Errorf("import legacy memory: %w", err)
		}
		if len(report.Failed) > 0 {
			slog.Warn("mcp server: some legacy memories were not imported", "dir", legacyDir, "failed", len(report.Failed))
		}
	}
	if storageType != config.MemoryStorageFile {
		return func() {}, nil
	}
	if _, err := worldStore.ApplyMemoryFileOutbox(ctx, ""); err != nil {
		return func() {}, fmt.Errorf("flush memory file outbox: %w", err)
	}
	if err := worldStore.RefreshMemoryFileProjection(ctx); err != nil {
		return func() {}, fmt.Errorf("refresh memory file projection: %w", err)
	}
	interval := cfg.Memory.FileStorage.FlushInterval
	if interval <= 0 {
		return func() {}, nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if _, err := worldStore.ApplyMemoryFileOutbox(runCtx, ""); err != nil && !errors.Is(err, context.Canceled) {
					slog.Error("mcp server: periodic memory file outbox flush failed", "err", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}, nil
}

func normalizeMCPMemoryOwner(userID, sessionID string) (world.MemoryOwner, error) {
	owner := world.MemoryOwner{
		UserID: strings.TrimSpace(userID), SessionID: strings.TrimSpace(sessionID),
	}
	if owner.SessionID != "" && owner.UserID == "" {
		return world.MemoryOwner{}, fmt.Errorf("--session-id requires --user-id")
	}
	return owner, nil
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
