package embedding

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"golang.org/x/sync/singleflight"
)

const defaultEmbeddingCacheEntries = 512

type cachedVector struct {
	key    string
	vector []float32
}

// CachedProvider memoizes embeddings by provider model and input content in a
// bounded LRU. Daimon is a long-running process, so an unbounded query cache
// would otherwise retain one full vector for every distinct prompt forever.
type CachedProvider struct {
	provider   Provider
	cache      map[string]*list.Element
	recency    *list.List
	maxEntries int
	mu         sync.Mutex
	flight     singleflight.Group
}

func NewCachedProvider(provider Provider) *CachedProvider {
	return newCachedProvider(provider, defaultEmbeddingCacheEntries)
}

func newCachedProvider(provider Provider, maxEntries int) *CachedProvider {
	if maxEntries <= 0 {
		maxEntries = defaultEmbeddingCacheEntries
	}
	return &CachedProvider{
		provider: provider, cache: make(map[string]*list.Element),
		recency: list.New(), maxEntries: maxEntries,
	}
}

func (p *CachedProvider) Embed(ctx context.Context, input string) ([]float32, error) {
	key := p.cacheKey(input)
	if vector, ok := p.get(key); ok {
		return vector, nil
	}
	result := p.flight.DoChan("one:"+key, func() (any, error) {
		if vector, ok := p.get(key); ok {
			return vector, nil
		}
		if p.provider == nil {
			return nil, fmt.Errorf("embedding provider unavailable")
		}
		vector, err := p.provider.Embed(ctx, input)
		if err != nil {
			return nil, err
		}
		if len(vector) > 0 {
			p.put(key, vector)
		}
		return append([]float32(nil), vector...), nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case outcome := <-result:
		if outcome.Err != nil {
			return nil, outcome.Err
		}
		vector, _ := outcome.Val.([]float32)
		return append([]float32(nil), vector...), nil
	}
}

func (p *CachedProvider) EmbedBatch(ctx context.Context, inputs []string) ([][]float32, error) {
	result := make([][]float32, len(inputs))
	positions := make(map[string][]int)
	keys := make([]string, 0, len(inputs))
	missing := make([]string, 0, len(inputs))
	for i, input := range inputs {
		key := p.cacheKey(input)
		if vector, ok := p.get(key); ok {
			result[i] = vector
			continue
		}
		if _, seen := positions[key]; !seen {
			keys = append(keys, key)
			missing = append(missing, input)
		}
		positions[key] = append(positions[key], i)
	}
	if len(missing) == 0 {
		return result, nil
	}
	batchKey := "batch:" + strings.Join(keys, ":")
	flight := p.flight.DoChan(batchKey, func() (any, error) {
		if p.provider == nil {
			return nil, fmt.Errorf("embedding provider unavailable")
		}
		return p.provider.EmbedBatch(ctx, missing)
	})
	var vectors [][]float32
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case outcome := <-flight:
		if outcome.Err != nil {
			return nil, outcome.Err
		}
		vectors, _ = outcome.Val.([][]float32)
	}
	if len(vectors) != len(missing) {
		return nil, fmt.Errorf("embedding batch: expected %d vectors, got %d", len(missing), len(vectors))
	}
	for i, key := range keys {
		vector := vectors[i]
		if len(vector) > 0 {
			p.put(key, vector)
		}
		for _, position := range positions[key] {
			result[position] = append([]float32(nil), vector...)
		}
	}
	return result, nil
}

func (p *CachedProvider) Model() string {
	if p == nil || p.provider == nil {
		return ""
	}
	return p.provider.Model()
}

func (p *CachedProvider) Dimensions() int {
	if p == nil || p.provider == nil {
		return 0
	}
	return p.provider.Dimensions()
}

func (p *CachedProvider) cacheKey(input string) string {
	sum := sha256.Sum256([]byte(p.Model() + "\x00" + input))
	return hex.EncodeToString(sum[:])
}

func (p *CachedProvider) get(key string) ([]float32, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	element, ok := p.cache[key]
	if !ok {
		return nil, false
	}
	p.recency.MoveToFront(element)
	entry := element.Value.(cachedVector)
	return append([]float32(nil), entry.vector...), true
}

func (p *CachedProvider) put(key string, vector []float32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if element, ok := p.cache[key]; ok {
		element.Value = cachedVector{key: key, vector: append([]float32(nil), vector...)}
		p.recency.MoveToFront(element)
		return
	}
	element := p.recency.PushFront(cachedVector{key: key, vector: append([]float32(nil), vector...)})
	p.cache[key] = element
	for len(p.cache) > p.maxEntries {
		oldest := p.recency.Back()
		if oldest == nil {
			break
		}
		delete(p.cache, oldest.Value.(cachedVector).key)
		p.recency.Remove(oldest)
	}
}
