package embedding

import (
	"context"
	"testing"
)

type countingProvider struct {
	calls      int
	batchCalls int
}

func (p *countingProvider) Embed(context.Context, string) ([]float32, error) {
	p.calls++
	return []float32{-0.5, 0.25}, nil
}
func (p *countingProvider) EmbedBatch(_ context.Context, inputs []string) ([][]float32, error) {
	p.batchCalls++
	p.calls += len(inputs)
	result := make([][]float32, len(inputs))
	for i := range result {
		result[i] = []float32{-0.5, 0.25}
	}
	return result, nil
}

func TestCachedProviderBoundsLRUAndBatchesMisses(t *testing.T) {
	base := &countingProvider{}
	cached := newCachedProvider(base, 2)
	vectors, err := cached.EmbedBatch(context.Background(), []string{"one", "two", "one"})
	if err != nil || base.batchCalls != 1 || base.calls != 2 || len(vectors) != 3 {
		t.Fatalf("batch calls=%d vectors=%v err=%v", base.calls, vectors, err)
	}
	if _, err := cached.Embed(context.Background(), "three"); err != nil {
		t.Fatal(err)
	}
	if len(cached.cache) != 2 {
		t.Fatalf("cache size=%d want=2", len(cached.cache))
	}
	if _, err := cached.Embed(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	if base.calls != 4 {
		t.Fatalf("evicted entry was not recomputed: calls=%d", base.calls)
	}
}
func (*countingProvider) Model() string   { return "count-v1" }
func (*countingProvider) Dimensions() int { return 2 }

func TestCachedProviderCachesAndReturnsCopies(t *testing.T) {
	base := &countingProvider{}
	cached := NewCachedProvider(base)
	first, err := cached.Embed(context.Background(), "same")
	if err != nil {
		t.Fatal(err)
	}
	first[0] = 99
	second, err := cached.Embed(context.Background(), "same")
	if err != nil {
		t.Fatal(err)
	}
	if base.calls != 1 || second[0] != -0.5 {
		t.Fatalf("calls=%d second=%v", base.calls, second)
	}
}
