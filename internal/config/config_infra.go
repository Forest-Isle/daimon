package config

type StoreConfig struct {
	Path string `yaml:"path"`
}

type MemoryConfig struct {
	Enabled bool `yaml:"enabled"`
	// StorageDir is migration-only: World imports legacy Markdown from this
	// directory but never reads or writes it during normal recall.
	StorageDir         string               `yaml:"storage_dir"`
	EmbeddingModel     string               `yaml:"embedding_model"`
	EmbeddingBaseURL   string               `yaml:"embedding_base_url"`
	OpenAIAPIKey       string               `yaml:"openai_api_key"`
	LocalEmbedding     LocalEmbeddingConfig `yaml:"local_embedding"`
	SemanticRetrieval  bool                 `yaml:"semantic_retrieval"`
	ContextTokenBudget int                  `yaml:"context_token_budget"`
}

// LocalEmbeddingConfig configures a local OpenAI-compatible embedding engine
// (Ollama) used as fallback when no valid OpenAI API key is set. Opt-in: when
// Enabled and no key is present, the engine is probed (and the model pulled if
// AutoPull) in the background; until ready, embedding degrades to no-op.
type LocalEmbeddingConfig struct {
	Enabled  bool   `yaml:"enabled"`   // default false
	Engine   string `yaml:"engine"`    // "ollama" (default; only engine supported)
	Model    string `yaml:"model"`     // default "nomic-embed-text" (768-dim)
	Host     string `yaml:"host"`      // default "http://localhost:11434"
	AutoPull bool   `yaml:"auto_pull"` // pull model via the running daemon if missing
}

type ServerConfig struct {
	Addr    string `yaml:"addr"`
	Token   string `yaml:"token"`
	Enabled bool   `yaml:"enabled"`
}

// HealthConfig configures the health check HTTP endpoint.
type HealthConfig struct {
	Port int `yaml:"port"` // default: 9090
}

type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

type TelemetryConfig struct {
	Enabled       bool   `yaml:"enabled"`
	TracePath     string `yaml:"trace_path"`
	ReplayEnabled bool   `yaml:"replay_enabled"`
	ReplayDir     string `yaml:"replay_dir"`
}
