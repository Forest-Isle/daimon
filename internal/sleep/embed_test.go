package sleep

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Forest-Isle/daimon/internal/world"
)

type stubEmbedder struct {
	errFor string
	seen   []string
}

func (s *stubEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	s.seen = append(s.seen, text)
	if s.errFor != "" && strings.Contains(text, s.errFor) {
		return nil, errors.New("embed failed")
	}
	return []float32{1, float32(len(text))}, nil
}

func (*stubEmbedder) Model() string   { return "stub-v1" }
func (*stubEmbedder) Dimensions() int { return 2 }

type batchStubEmbedder struct {
	individualCalls int
	batchCalls      int
}

func (s *batchStubEmbedder) Embed(context.Context, string) ([]float32, error) {
	s.individualCalls++
	return []float32{1, 1}, nil
}

func (s *batchStubEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	s.batchCalls++
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = []float32{1, float32(i + 1)}
	}
	return vectors, nil
}

func (*batchStubEmbedder) Model() string   { return "batch-v1" }
func (*batchStubEmbedder) Dimensions() int { return 2 }

func TestEmbedJobRun(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name         string
		embedder     *stubEmbedder
		wantSummary  string
		wantMissing  []string
		wantEmbedded []string
		wantError    bool
	}{
		{
			name:         "embeds pending rows",
			embedder:     &stubEmbedder{},
			wantSummary:  "embedded 2 journal and 1 memory records",
			wantEmbedded: []string{"j1", "j2", "j3"},
		},
		{
			name:         "skips failed rows and continues",
			embedder:     &stubEmbedder{errFor: "bad"},
			wantSummary:  "embedded 1 journal and 1 memory records",
			wantMissing:  []string{"j2"},
			wantEmbedded: []string{"j1", "j3"},
			wantError:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := openWorldStore(t)
			entries := []world.JournalEntry{
				{ID: "j1", Kind: "fact", Summary: "good one", OccurredAt: "2030-01-01T00:00:00Z"},
				{ID: "j2", Kind: "decision", Summary: "bad row", Detail: "detail", OccurredAt: "2030-01-02T00:00:00Z"},
				{ID: "j3", Kind: "outcome", Summary: "good three", OccurredAt: "2030-01-03T00:00:00Z"},
			}
			for _, entry := range entries {
				if err := ws.AppendJournal(ctx, entry); err != nil {
					t.Fatalf("AppendJournal(%s) error = %v", entry.ID, err)
				}
			}

			summary, err := NewEmbedJob(ws, tc.embedder).Run(ctx)
			if (err != nil) != tc.wantError {
				t.Fatalf("Run() error = %v", err)
			}
			if summary != tc.wantSummary {
				t.Fatalf("summary = %q, want %q", summary, tc.wantSummary)
			}

			assertEmbeddingState(t, ws, tc.embedder, tc.wantEmbedded, true)
			assertEmbeddingState(t, ws, tc.embedder, tc.wantMissing, false)
		})
	}
}

func TestEmbedJobNilEmbedderNoop(t *testing.T) {
	ws := openWorldStore(t)
	ctx := context.Background()
	if err := ws.AppendJournal(ctx, world.JournalEntry{ID: "j1", Kind: "fact", Summary: "pending"}); err != nil {
		t.Fatalf("AppendJournal() error = %v", err)
	}

	summary, err := NewEmbedJob(ws, nil).Run(ctx)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if summary != "semantic embedding disabled" {
		t.Fatalf("summary = %q", summary)
	}
	assertEmbeddingState(t, ws, &stubEmbedder{}, []string{"j1"}, false)
}

func TestEmbedJobUsesProviderBatchCapability(t *testing.T) {
	ws := openWorldStore(t)
	ctx := context.Background()
	for _, entry := range []world.JournalEntry{
		{ID: "j1", Kind: "decision", Summary: "first"},
		{ID: "j2", Kind: "outcome", Summary: "second"},
	} {
		if err := ws.AppendJournal(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	embedder := &batchStubEmbedder{}
	if _, err := NewEmbedJob(ws, embedder).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if embedder.batchCalls != 1 || embedder.individualCalls != 0 {
		t.Fatalf("batch=%d individual=%d", embedder.batchCalls, embedder.individualCalls)
	}
}

func assertEmbeddingState(t *testing.T, ws *world.Store, embedder *stubEmbedder, ids []string, wantPresent bool) {
	t.Helper()
	pending, err := ws.ListPendingEmbeddings(context.Background(), embedder.Model(), embedder.Dimensions(), 100)
	if err != nil {
		t.Fatalf("ListPendingEmbeddings() error = %v", err)
	}
	pendingByID := make(map[string]bool, len(pending))
	for _, target := range pending {
		pendingByID[target.ID] = true
	}
	for _, id := range ids {
		gotPresent := !pendingByID[id]
		if gotPresent != wantPresent {
			t.Fatalf("embedding present for %s = %v, want %v; pending = %#v", id, gotPresent, wantPresent, pending)
		}
	}
}
