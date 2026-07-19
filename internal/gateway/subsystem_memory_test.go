package gateway

import (
	"context"
	"testing"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/config"
)

func TestInitMemorySystemKeepsWorldContextBudgetWhenMemoryToolDisabled(t *testing.T) {
	cfg := &config.Config{}
	cfg.Memory.ContextTokenBudget = 777
	builder := agent.NewDepsBuilder()

	InitMemorySystem(context.Background(), &FeatureSubsystem{}, cfg, builder, nil, nil)

	if builder.Memory.ContextTokenBudget != 777 {
		t.Fatalf("context token budget = %d, want 777", builder.Memory.ContextTokenBudget)
	}
}
