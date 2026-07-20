package world

import (
	"context"
	"reflect"
	"testing"
)

// seedRetrieval populates a store with journal entries and commitments for
// retrieval tests, exercising the FTS sync triggers via the normal write paths.
func seedRetrieval(t *testing.T) *Store {
	t.Helper()
	db := openWorldTestDB(t)
	s := NewStore(db.DB)
	ctx := context.Background()

	entries := []JournalEntry{
		{ID: "j1", Kind: "decision", Summary: "chose SQLite for local storage", Detail: "embedded, zero-ops, fits sovereignty"},
		{ID: "j2", Kind: "outcome", Summary: "deployed the telegram channel", Detail: "long polling adapter live"},
		{ID: "j3", Kind: "fact", Summary: "user prefers dark mode", Detail: "mentioned during onboarding"},
		{ID: "j4", Kind: "correction", Summary: "renamed module to daimon", Detail: "was punkopunko, now github.com/Forest-Isle/daimon"},
	}
	for _, e := range entries {
		if err := s.AppendJournal(ctx, e); err != nil {
			t.Fatalf("AppendJournal(%s): %v", e.ID, err)
		}
	}

	commits := []Commitment{
		{ID: "c1", Kind: "project", Title: "ship the daimon re-founding", Body: "strangler migration on refound/daimon branch"},
		{ID: "c2", Kind: "promise", Title: "keep storage local", Body: "no cloud sync of personal data"},
	}
	for _, c := range commits {
		if err := s.CreateCommitment(ctx, c); err != nil {
			t.Fatalf("CreateCommitment(%s): %v", c.ID, err)
		}
	}
	return s
}

func ids(hits []Hit) map[string]bool {
	m := make(map[string]bool, len(hits))
	for _, h := range hits {
		m[h.Source+":"+h.ID] = true
	}
	return m
}

func TestRetrieveDerivesOwnerAndSensitivityFromDataAccess(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	for _, record := range []MemoryRecord{
		{ID: "retrieve-u1-public", Scope: MemoryScopeUser, UserID: "u1", Content: "shared retrieval marker public"},
		{ID: "retrieve-u1-private", Scope: MemoryScopeUser, UserID: "u1", Content: "shared retrieval marker private", Sensitivity: MemoryPrivate},
		{ID: "retrieve-u2-public", Scope: MemoryScopeUser, UserID: "u2", Content: "shared retrieval marker foreign"},
	} {
		if _, _, err := store.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	u1ctx := WithPrincipal(context.Background(), Principal{UserID: "u1", SessionID: "s1"})
	hits, err := store.Retrieve(u1ctx, Query{
		Text: "shared retrieval marker", Kinds: []string{"semantic"},
		UserID: "u2", IncludeSecret: true, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := ids(hits)
	if len(got) != 2 || !got["memory:retrieve-u1-public"] ||
		!got["memory:retrieve-u1-private"] || got["memory:retrieve-u2-public"] {
		t.Fatalf("retrieval owner escalation: %v", got)
	}

	trainingCtx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1"}, Use: UseTraining,
	})
	hits, err = store.Retrieve(trainingCtx, Query{
		Text: "shared retrieval marker", Kinds: []string{"semantic"}, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	got = ids(hits)
	if len(got) != 1 || !got["memory:retrieve-u1-public"] {
		t.Fatalf("training retrieval policy: %v", got)
	}
}

func TestRetrieve_FindsAcrossJournalAndCommitments(t *testing.T) {
	s := seedRetrieval(t)
	ctx := context.Background()

	hits, err := s.Retrieve(ctx, Query{Text: "daimon storage"})
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected hits for 'daimon storage', got none")
	}
	got := ids(hits)
	// "storage" hits j1 (SQLite for local storage) and c2 (keep storage local);
	// "daimon" hits j4, c1. The merged set must span both sources.
	hasJournal, hasCommit := false, false
	for _, h := range hits {
		switch h.Source {
		case "journal":
			hasJournal = true
		case "commitment":
			hasCommit = true
		}
	}
	if !hasJournal || !hasCommit {
		t.Fatalf("expected hits from both sources, got %v", got)
	}
}

func TestRetrieve_TermMatchesRightEntry(t *testing.T) {
	s := seedRetrieval(t)
	hits, err := s.Retrieve(context.Background(), Query{Text: "telegram", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].Source != "journal" || hits[0].ID != "j2" {
		t.Fatalf("top hit for 'telegram' should be j2, got %+v", hits)
	}
}

func TestRetrieve_KindFilter(t *testing.T) {
	s := seedRetrieval(t)
	hits, err := s.Retrieve(context.Background(), Query{Text: "daimon storage telegram dark", Kinds: []string{"fact"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.Source == "journal" && h.Kind != "fact" {
			t.Fatalf("kind filter leaked non-fact journal hit: %+v", h)
		}
	}
}

func TestRetrieve_EmptyQueryReturnsRecent(t *testing.T) {
	s := seedRetrieval(t)
	hits, err := s.Retrieve(context.Background(), Query{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("empty query should return 2 recent journal hits, got %d", len(hits))
	}
	for _, h := range hits {
		if h.Source != "journal" {
			t.Fatalf("recent default should be journal only, got %s", h.Source)
		}
	}
}

func TestRetrieve_LimitRespected(t *testing.T) {
	s := seedRetrieval(t)
	hits, err := s.Retrieve(context.Background(), Query{Text: "daimon storage telegram dark local", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) > 2 {
		t.Fatalf("limit 2 exceeded: got %d", len(hits))
	}
}

func TestRetrieve_NilEmbedderLeavesLexicalResultsUnchanged(t *testing.T) {
	s := seedRetrieval(t)
	ctx := context.Background()

	want, err := s.Retrieve(ctx, Query{Text: "daimon storage", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	s.SetEmbedder(nil)
	got, err := s.Retrieve(ctx, Query{Text: "daimon storage", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Retrieve with nil embedder changed results:\ngot  %#v\nwant %#v", got, want)
	}
}

func TestRetrieve_NoMatchReturnsEmpty(t *testing.T) {
	s := seedRetrieval(t)
	hits, err := s.Retrieve(context.Background(), Query{Text: "kubernetes helm chart"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("unrelated query should return no hits, got %+v", hits)
	}
}

func TestRetrieve_TriggerSyncOnUpdateAndDelete(t *testing.T) {
	s := seedRetrieval(t)
	ctx := context.Background()

	// Delete j2: it must drop out of FTS results.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM journal WHERE id = 'j2'`); err != nil {
		t.Fatal(err)
	}
	hits, err := s.Retrieve(ctx, Query{Text: "telegram"})
	if err != nil {
		t.Fatal(err)
	}
	if ids(hits)["journal:j2"] {
		t.Fatal("deleted journal entry still returned by FTS")
	}
}

func TestRetrieve_UsesRolledUpSourceAsLowWeightArchive(t *testing.T) {
	db := openWorldTestDB(t)
	s := NewStore(db.DB)
	ctx := context.Background()
	if _, err := db.Exec(`
		INSERT INTO journal (id, kind, summary, detail, rollup_id)
		VALUES ('j_null_rollup', 'decision', 'unrolled null marker', '', NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendJournal(ctx, JournalEntry{
		ID: "j_folded", Kind: "decision", Summary: "retired alpha deployment", Detail: "raw deployment detail",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rollup(ctx, "retired alpha deployment summary", []string{"j_folded"}); err != nil {
		t.Fatal(err)
	}

	hits, err := s.Retrieve(ctx, Query{Text: "retired alpha deployment"})
	if err != nil {
		t.Fatal(err)
	}
	if !ids(hits)["journal_archive:j_folded"] {
		t.Fatalf("folded raw detail must remain reachable as archive fallback: %+v", hits)
	}
	if len(hits) < 2 || hits[0].Kind != "rollup" {
		t.Fatalf("archive source should rank below its rollup summary: %+v", hits)
	}
	nullHits, err := s.Retrieve(ctx, Query{Text: "unrolled null marker"})
	if err != nil {
		t.Fatal(err)
	}
	if !ids(nullHits)["journal:j_null_rollup"] {
		t.Fatalf("legacy NULL rollup marker was treated as folded: %+v", nullHits)
	}

	hits, err = s.Retrieve(ctx, Query{Text: "retired alpha deployment", IncludeRolledUp: true})
	if err != nil {
		t.Fatal(err)
	}
	if !ids(hits)["journal:j_folded"] {
		t.Fatalf("explicit historical retrieval missing folded source: %+v", hits)
	}
}

func TestSanitizeFTSQuery(t *testing.T) {
	cases := map[string]string{
		"":                    "",
		"hello world":         "hello world",
		"a OR b AND c":        "a b c", // boolean keywords dropped; valid single-character terms remain
		"rm -rf /tmp":         "rm -rf tmp",
		"quoted \"thing\" ok": "quoted thing ok",
		"x":                   "x",
	}
	for in, want := range cases {
		if got := sanitizeFTSQuery(in); got != want {
			t.Fatalf("sanitizeFTSQuery(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRetrieveDistinguishesSingleCharacterAndPunctuationFromEmptyQuery(t *testing.T) {
	s := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	if _, _, err := s.Remember(ctx, MemoryRecord{
		ID: "memory-c", Scope: MemoryScopeGlobal, Content: "C language toolchain",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendJournal(ctx, JournalEntry{
		ID: "recent-journal", Kind: "outcome", Summary: "unrelated recent activity",
	}); err != nil {
		t.Fatal(err)
	}

	hits, err := s.Retrieve(ctx, Query{Text: "C", Kinds: []string{"semantic"}})
	if err != nil || len(hits) == 0 || hits[0].ID != "memory-c" {
		t.Fatalf("single-character recall hits=%+v err=%v", hits, err)
	}
	hits, err = s.Retrieve(ctx, Query{Text: "***"})
	if err != nil || len(hits) != 0 {
		t.Fatalf("punctuation query returned recent history: hits=%+v err=%v", hits, err)
	}
}
