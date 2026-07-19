package gateway

import (
	"testing"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/config"
)

func TestInitMemorySystemKeepsWorldContextBudgetWhenLegacyMemoryDisabled(t *testing.T) {
	cfg := &config.Config{}
	cfg.Memory.ContextTokenBudget = 777
	builder := agent.NewDepsBuilder()

	InitMemorySystem(&FeatureSubsystem{}, cfg, builder, nil, nil, nil)

	if builder.Memory.ContextTokenBudget != 777 {
		t.Fatalf("context token budget = %d, want 777", builder.Memory.ContextTokenBudget)
	}
}
