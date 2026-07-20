package sleep

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Forest-Isle/daimon/internal/store"
	"github.com/Forest-Isle/daimon/internal/world"
)

// stubSummarizer records the content it was asked to summarize and returns a
// fixed digest (or error), so the digest job is tested deterministically.
type stubSummarizer struct {
	out      string
	err      error
	gotInput string
}

type recordingDigestSummarizer struct{ inputs []string }

func (s *recordingDigestSummarizer) Complete(_ context.Context, _, input string) (string, error) {
	s.inputs = append(s.inputs, input)
	return "partition digest", nil
}

func (s *stubSummarizer) Complete(_ context.Context, _, userMessage string) (string, error) {
	s.gotInput = userMessage
	return s.out, s.err
}

func openWorldStore(t *testing.T) *world.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "sleep.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return world.NewStore(db.DB)
}

func TestDigestJobWritesRetrievableCanonicalMemory(t *testing.T) {
	ws := openWorldStore(t)
	ctx := context.Background()
	if err := ws.AppendJournal(ctx, world.JournalEntry{ID: "j1", Kind: "decision", Summary: "chose SQLite for storage"}); err != nil {
		t.Fatal(err)
	}
	sum := &stubSummarizer{out: "You are maintaining a local-first agent. Recent focus: storage choices."}
	job := NewDigestJob(ws, sum)

	msg, err := job.Run(ctx)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(msg, "regenerated") {
		t.Fatalf("unexpected job summary: %q", msg)
	}
	// The journal entry it summarized must have reached the summarizer input.
	if !strings.Contains(sum.gotInput, "chose SQLite for storage") {
		t.Fatalf("journal entry not fed to summarizer:\n%s", sum.gotInput)
	}

	// The digest must be persisted as a retrievable canonical memory.
	hits, err := ws.Retrieve(ctx, world.Query{Text: "storage"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, h := range hits {
		if h.ID == digestMemoryID && h.Source == "memory" && h.Kind == string(world.MemoryAutobiographical) {
			found = true
		}
	}
	if !found {
		t.Fatalf("self-digest memory not retrievable: %+v", hits)
	}
}

func TestDigestJobReplacesPriorDigest(t *testing.T) {
	ws := openWorldStore(t)
	ctx := context.Background()
	if err := ws.AppendJournal(ctx, world.JournalEntry{ID: "j1", Kind: "outcome", Summary: "shipped feature"}); err != nil {
		t.Fatal(err)
	}
	job := NewDigestJob(ws, &stubSummarizer{out: "first digest"})
	if _, err := job.Run(ctx); err != nil {
		t.Fatal(err)
	}
	job2 := NewDigestJob(ws, &stubSummarizer{out: "second digest"})
	if _, err := job2.Run(ctx); err != nil {
		t.Fatal(err)
	}

	entries, err := ws.ListMemories(ctx, world.MemoryQuery{AllOwners: true, IncludeHistorical: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	var detail string
	for _, e := range entries {
		if e.ID == digestMemoryID {
			count++
			detail = e.Content
		}
	}
	if count != 1 {
		t.Fatalf("expected 1 digest memory after replace, got %d", count)
	}
	if detail != "second digest" {
		t.Fatalf("digest not replaced with latest, got %q", detail)
	}
}

func TestDigestJobEmptyWorldSkips(t *testing.T) {
	ws := openWorldStore(t)
	sum := &stubSummarizer{out: "should not be called"}
	job := NewDigestJob(ws, sum)
	msg, err := job.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(msg, "nothing to digest") {
		t.Fatalf("empty world should skip, got %q", msg)
	}
	if sum.gotInput != "" {
		t.Fatal("summarizer should not be called for an empty world")
	}
}

func TestDigestJobWithOnlyPriorDigestSkipsWithoutBlamingSummarizer(t *testing.T) {
	ws := openWorldStore(t)
	ctx := context.Background()
	if err := ws.PutSystemMemory(ctx, world.MemoryRecord{
		ID: digestMemoryID, Kind: world.MemoryAutobiographical,
		Scope: world.MemoryScopeGlobal, Content: "prior digest", Source: "sleep_digest",
	}); err != nil {
		t.Fatal(err)
	}
	sum := &stubSummarizer{out: "should not be called"}
	msg, err := NewDigestJob(ws, sum).Run(ctx)
	if err != nil || msg != "nothing new to digest" || sum.gotInput != "" {
		t.Fatalf("msg=%q input=%q err=%v", msg, sum.gotInput, err)
	}
}

func TestDigestJobSummarizerErrorPropagates(t *testing.T) {
	ws := openWorldStore(t)
	ctx := context.Background()
	if err := ws.AppendJournal(ctx, world.JournalEntry{ID: "j1", Kind: "outcome", Summary: "did a thing"}); err != nil {
		t.Fatal(err)
	}
	job := NewDigestJob(ws, &stubSummarizer{err: errors.New("llm down")})
	if _, err := job.Run(ctx); err == nil {
		t.Fatal("summarizer error should propagate")
	}
}

func TestDigestJobNeverCombinesOwnerPartitions(t *testing.T) {
	ws := openWorldStore(t)
	ctx := context.Background()
	for _, record := range []world.MemoryRecord{
		{ID: "u1-fact", Scope: world.MemoryScopeUser, UserID: "u1", Content: "ALPHA_OWNER_ONLY"},
		{ID: "u2-fact", Scope: world.MemoryScopeUser, UserID: "u2", Content: "BETA_OWNER_ONLY"},
	} {
		if _, _, err := ws.Remember(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	summarizer := &recordingDigestSummarizer{}
	if _, err := NewDigestJob(ws, summarizer).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(summarizer.inputs) != 2 {
		t.Fatalf("digest calls=%d inputs=%v", len(summarizer.inputs), summarizer.inputs)
	}
	for _, input := range summarizer.inputs {
		if strings.Contains(input, "ALPHA_OWNER_ONLY") && strings.Contains(input, "BETA_OWNER_ONLY") {
			t.Fatalf("owners combined in one digest prompt: %s", input)
		}
	}
	records, err := ws.ListMemories(ctx, world.MemoryQuery{AllOwners: true, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	digestOwners := map[string]bool{}
	for _, record := range records {
		if record.Source == "sleep_digest" {
			digestOwners[record.UserID] = true
		}
	}
	if !digestOwners["u1"] || !digestOwners["u2"] || len(digestOwners) != 2 {
		t.Fatalf("digest owners=%v records=%+v", digestOwners, records)
	}
}

func TestDigestInheritsStrictestPartitionSensitivity(t *testing.T) {
	ws := openWorldStore(t)
	ctx := context.Background()
	if _, _, err := ws.Remember(ctx, world.MemoryRecord{
		ID: "private-digest-source", Scope: world.MemoryScopeUser, UserID: "u1",
		Content: "private launch planning", Sensitivity: world.MemoryPrivate,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ws.CreateCommitment(ctx, world.Commitment{
		ID: "private-digest-commitment", Kind: "project", State: "active",
		Scope: world.MemoryScopeUser, UserID: "u1", Title: "private milestone",
		Sensitivity: world.MemoryPrivate,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewDigestJob(ws, &stubSummarizer{out: "private synthesized digest"}).Run(ctx); err != nil {
		t.Fatal(err)
	}
	partition := world.MemoryPartition{Scope: world.MemoryScopeUser, UserID: "u1"}
	record, err := ws.GetMemory(world.WithPrincipal(context.Background(), world.Principal{UserID: "u1"}),
		digestID(partition))
	if err != nil {
		t.Fatal(err)
	}
	if record.Source != "sleep_digest" || record.Sensitivity != world.MemoryPrivate {
		t.Fatalf("digest=%+v", record)
	}
}

func TestDigestJobKeepsCommitmentsInTheirExactOwnerPartition(t *testing.T) {
	ws := openWorldStore(t)
	ctx := context.Background()
	for _, commitment := range []world.Commitment{
		{ID: "commitment-u1", Kind: "project", Title: "ALPHA_COMMITMENT",
			Scope: world.MemoryScopeUser, UserID: "u1"},
		{ID: "commitment-u2", Kind: "project", Title: "BETA_COMMITMENT",
			Scope: world.MemoryScopeUser, UserID: "u2"},
	} {
		if err := ws.CreateCommitment(ctx, commitment); err != nil {
			t.Fatal(err)
		}
	}
	summarizer := &recordingDigestSummarizer{}
	if _, err := NewDigestJob(ws, summarizer).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(summarizer.inputs) != 2 {
		t.Fatalf("digest calls=%d inputs=%v", len(summarizer.inputs), summarizer.inputs)
	}
	for _, input := range summarizer.inputs {
		if strings.Contains(input, "ALPHA_COMMITMENT") && strings.Contains(input, "BETA_COMMITMENT") {
			t.Fatalf("commitment owners combined in one prompt: %s", input)
		}
	}
}
