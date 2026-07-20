package embedding

import (
	"context"
	"sync"
	"sync/atomic"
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

type blockingProvider struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (p *blockingProvider) Embed(context.Context, string) ([]float32, error) {
	if p.calls.Add(1) == 1 {
		close(p.started)
	}
	<-p.release
	return []float32{1, 2}, nil
}

func (p *blockingProvider) EmbedBatch(ctx context.Context, inputs []string) ([][]float32, error) {
	result := make([][]float32, len(inputs))
	for index, input := range inputs {
		vector, err := p.Embed(ctx, input)
		if err != nil {
			return nil, err
		}
		result[index] = vector
	}
	return result, nil
}

func (*blockingProvider) Model() string   { return "blocking-v1" }
func (*blockingProvider) Dimensions() int { return 2 }

func TestCachedProviderSingleflightCoalescesConcurrentQueryEmbedding(t *testing.T) {
	base := &blockingProvider{started: make(chan struct{}), release: make(chan struct{})}
	cached := NewCachedProvider(base)
	const callers = 24
	var wait sync.WaitGroup
	wait.Add(callers)
	errors := make(chan error, callers)
	for range callers {
		go func() {
			defer wait.Done()
			vector, err := cached.Embed(context.Background(), "same concurrent query")
			if err == nil && (len(vector) != 2 || vector[0] != 1) {
				err = context.Canceled
			}
			errors <- err
		}()
	}
	<-base.started
	close(base.release)
	wait.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls := base.calls.Load(); calls != 1 {
		t.Fatalf("underlying concurrent calls=%d, want 1", calls)
	}
}
