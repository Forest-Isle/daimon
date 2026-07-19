package gateway

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/appdir"
	"github.com/Forest-Isle/daimon/internal/config"
	"github.com/Forest-Isle/daimon/internal/tool"
	"github.com/Forest-Isle/daimon/internal/world"
)

type MemorySubsystem struct {
	store     *world.Store
	legacyDir string
}

func (ms *MemorySubsystem) Name() string                  { return "memory" }
func (ms *MemorySubsystem) Start(_ context.Context) error { return nil }
func (ms *MemorySubsystem) Stop(_ context.Context) error  { return nil }
func (ms *MemorySubsystem) Store() *world.Store           { return ms.store }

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
	ms := &MemorySubsystem{store: store, legacyDir: legacyMemoryDir(cfg)}
	if store == nil {
		slog.Error("memory: canonical World store unavailable")
		return ms
	}

	// Import is intentionally independent of the runtime feature flag: disabling
	// the memory tool must not strand pre-V2 durable data during an upgrade.
	report, err := store.ImportLegacyDirectory(ctx, ms.legacyDir)
	if err != nil {
		slog.Error("memory: legacy import failed", "dir", ms.legacyDir, "err", err)
	} else if report.Imported > 0 || report.Skipped > 0 || len(report.Failed) > 0 {
		slog.Info("memory: legacy import complete",
			"dir", ms.legacyDir, "imported", report.Imported,
			"skipped", report.Skipped, "failed", len(report.Failed))
		for _, failure := range report.Failed {
			slog.Warn("memory: legacy file not imported", "path", failure.Path, "err", failure.Err)
		}
	}

	if features.IsEnabled("memory") && toolsReg != nil {
		toolsReg.Register(tool.NewMemoryTool(store))
		slog.Info("memory: canonical World memory tool registered")
	}
	return ms
}

func legacyMemoryDir(cfg *config.Config) string {
	dir := strings.TrimSpace(cfg.Memory.StorageDir)
	if dir == "" {
		return filepath.Join(appdir.BaseDir(), "memory")
	}
	if strings.HasPrefix(dir, "~/") {
		return filepath.Join(filepath.Dir(appdir.BaseDir()), dir[2:])
	}
	return dir
}
