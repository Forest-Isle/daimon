package embedding

import "context"

// Provider generates semantic vectors and exposes the model identity used to
// create them. Model and dimension are persisted with every vector so an index
// can be rebuilt safely when the provider changes.
type Provider interface {
	Embed(ctx context.Context, text string) ([]float32, error)
	EmbedBatch(ctx context.Context, texts []string) ([][]float32, error)
	Model() string
	Dimensions() int
}

// Noop is the explicit disabled provider.
type Noop struct{}

func (*Noop) Embed(context.Context, string) ([]float32, error) { return nil, nil }

func (*Noop) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	return make([][]float32, len(texts)), nil
}

func (*Noop) Model() string   { return "" }
func (*Noop) Dimensions() int { return 0 }
