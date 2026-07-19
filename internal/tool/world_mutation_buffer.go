package tool

import (
	"context"
	"sync"

	"github.com/Forest-Isle/daimon/internal/world"
)

// WorldMutationBuffer holds durable World writes proposed by tools during one
// episode. The runner drains the snapshot into ApplyOutcome, so tool writes and
// the outcome journal marker share one idempotent transaction.
type WorldMutationBuffer struct {
	mu        sync.Mutex
	mutations []world.Mutation
}

// Stage appends one mutation while preserving ownership of its JSON body.
func (b *WorldMutationBuffer) Stage(mutation world.Mutation) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	mutation.Body = append([]byte(nil), mutation.Body...)
	b.mutations = append(b.mutations, mutation)
}

// Snapshot returns an immutable copy in tool-call order.
func (b *WorldMutationBuffer) Snapshot() []world.Mutation {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	result := make([]world.Mutation, len(b.mutations))
	for i, mutation := range b.mutations {
		mutation.Body = append([]byte(nil), mutation.Body...)
		result[i] = mutation
	}
	return result
}

type worldMutationBufferCtxKey struct{}

// WithWorldMutationBuffer attaches the per-episode durable-write buffer.
func WithWorldMutationBuffer(ctx context.Context, buffer *WorldMutationBuffer) context.Context {
	if buffer == nil {
		return ctx
	}
	return context.WithValue(ctx, worldMutationBufferCtxKey{}, buffer)
}

// WorldMutationBufferFromContext returns the active episode buffer, if any.
func WorldMutationBufferFromContext(ctx context.Context) *WorldMutationBuffer {
	buffer, _ := ctx.Value(worldMutationBufferCtxKey{}).(*WorldMutationBuffer)
	return buffer
}
