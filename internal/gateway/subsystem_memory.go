package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/appdir"
	"github.com/Forest-Isle/daimon/internal/config"
	"github.com/Forest-Isle/daimon/internal/tool"
	"github.com/Forest-Isle/daimon/internal/world"
)

type MemorySubsystem struct {
	store         *world.Store
	legacyDir     string
	storageType   config.MemoryStorageType
	flushInterval time.Duration
	initErr       error

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func (ms *MemorySubsystem) Name() string        { return "memory" }
func (ms *MemorySubsystem) Store() *world.Store { return ms.store }

func (ms *MemorySubsystem) Start(ctx context.Context) error {
	if ms == nil {
		return nil
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.cancel != nil {
		return nil
	}
	if ms.initErr != nil {
		return ms.initErr
	}
	if ms.store == nil || ms.storageType != config.MemoryStorageFile {
		return nil
	}
	if _, err := ms.store.ApplyMemoryFileOutbox(ctx, ""); err != nil {
		return fmt.Errorf("flush memory file outbox: %w", err)
	}
	if err := ms.store.RefreshMemoryFileProjection(ctx); err != nil {
		return fmt.Errorf("refresh memory file projection: %w", err)
	}
	if ms.flushInterval <= 0 {
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	ms.cancel, ms.done = cancel, done
	go ms.runFileOutbox(runCtx, done)
	return nil
}

func (ms *MemorySubsystem) runFileOutbox(ctx context.Context, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(ms.flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := ms.store.ApplyMemoryFileOutbox(ctx, ""); err != nil && !errors.Is(err, context.Canceled) {
				slog.Error("memory: periodic file outbox flush failed", "err", err)
			}
		}
	}
}

func (ms *MemorySubsystem) Stop(ctx context.Context) error {
	if ms == nil {
		return nil
	}
	ms.mu.Lock()
	cancel, done := ms.cancel, ms.done
	ms.cancel, ms.done = nil, nil
	ms.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func InitMemorySystem(
	ctx context.Context,
	features *FeatureSubsystem,
	cfg *config.Config,
	builder *agent.DepsBuilder,
	store *world.Store,
	toolsReg *tool.Registry,
) *MemorySubsystem {
	builder.Memory.World = store
	builder.Memory.ContextTokenBudget = cfg.Memory.ContextTokenBudget
	storageType := cfg.Memory.StorageType
	if storageType == "" {
		storageType = config.MemoryStorageFile
	}
	if strings.TrimSpace(cfg.Memory.StorageDir) == "" {
		cfg.Memory.StorageDir = filepath.Join(appdir.BaseDir(), "memory")
	}
	ms := &MemorySubsystem{
		store: store, legacyDir: legacyMemoryDir(cfg), storageType: storageType,
		flushInterval: cfg.Memory.FileStorage.FlushInterval,
	}
	if store == nil {
		slog.Error("memory: canonical World store unavailable")
		return ms
	}
	keyPath := filepath.Join(appdir.BaseDir(), "world", "memory.key")
	provider, keyErr := world.OpenConfiguredSecretKeyProvider(keyPath)
	if keyErr != nil {
		slog.Error("memory: secret key unavailable; secret operations will fail closed", "path", keyPath, "err", keyErr)
	} else if report, configureErr := store.ConfigureSecretStorage(ctx, provider); configureErr != nil {
		slog.Error("memory: secret storage configuration failed", "err", configureErr)
	} else if report.MemoriesEncrypted+report.CandidatesEncrypted+report.JournalsEncrypted+
		report.CommitmentsEncrypted > 0 {
		slog.Info("memory: encrypted legacy secret rows", "memories", report.MemoriesEncrypted,
			"candidates", report.CandidatesEncrypted, "journals", report.JournalsEncrypted,
			"commitments", report.CommitmentsEncrypted,
			"key_id", report.KeyID, "compacted", report.Compacted)
	}
	if err := store.ConfigureMemoryFileStorage(ctx, cfg.Memory.StorageDir, string(storageType)); err != nil {
		ms.initErr = fmt.Errorf("configure canonical memory storage: %w", err)
		slog.Error("memory: canonical storage configuration failed", "err", ms.initErr)
	}

	// Legacy import is explicit and must never point at the canonical file root.
	if ms.legacyDir != "" && ms.initErr == nil {
		report, err := store.ImportLegacyDirectory(ctx, ms.legacyDir)
		if err != nil {
			ms.initErr = fmt.Errorf("import legacy memory: %w", err)
			slog.Error("memory: legacy import failed", "dir", ms.legacyDir, "err", err)
		} else if report.Imported > 0 || report.Skipped > 0 || len(report.Failed) > 0 {
			slog.Info("memory: legacy import complete",
				"dir", ms.legacyDir, "imported", report.Imported,
				"skipped", report.Skipped, "failed", len(report.Failed))
			for _, failure := range report.Failed {
				slog.Warn("memory: legacy file not imported", "path", failure.Path, "err", failure.Err)
			}
		}
	}

	if features.IsEnabled("memory") && toolsReg != nil {
		toolsReg.Register(tool.NewMemoryTool(store))
		slog.Info("memory: canonical World memory tool registered")
	}
	return ms
}

func legacyMemoryDir(cfg *config.Config) string {
	dir := strings.TrimSpace(cfg.Memory.LegacyStorageDir)
	if dir == "" {
		return ""
	}
	if strings.HasPrefix(dir, "~/") {
		return filepath.Join(filepath.Dir(appdir.BaseDir()), dir[2:])
	}
	return dir
}
