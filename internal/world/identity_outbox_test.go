package world

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func identityWriteMutation(t *testing.T, path, before, after string) Mutation {
	t.Helper()
	body, err := json.Marshal(IdentityWriteIntent{
		Content:      after,
		ExpectedHash: IdentityContentHash(before),
		ContentHash:  IdentityContentHash(after),
	})
	if err != nil {
		t.Fatal(err)
	}
	return Mutation{Op: "identity.write", Target: path, Body: body}
}

func TestIdentityOutboxAppliesCommittedWriteIdempotently(t *testing.T) {
	db := openWorldTestDB(t)
	store := NewStore(db.DB)
	identity := Identity{Dir: filepath.Join(t.TempDir(), "identity")}
	ctx := context.Background()

	if err := store.ApplyOutcome(ctx, "ep_identity", []Mutation{
		identityWriteMutation(t, "preferences/coding.md", "", "prefer small modules\n"),
	}, "updated identity", OutcomeMeta{}); err != nil {
		t.Fatalf("ApplyOutcome() error = %v", err)
	}
	target := filepath.Join(identity.Dir, "preferences", "coding.md")
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("identity side effect ran inside DB transaction: %v", err)
	}

	paths, err := store.ApplyIdentityOutbox(ctx, identity, "ep_identity")
	if err != nil {
		t.Fatalf("ApplyIdentityOutbox() error = %v", err)
	}
	if len(paths) != 1 || paths[0] != "preferences/coding.md" {
		t.Fatalf("applied paths = %#v", paths)
	}
	content, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "prefer small modules\n" {
		t.Fatalf("identity content = %q", content)
	}

	paths, err = store.ApplyIdentityOutbox(ctx, identity, "ep_identity")
	if err != nil {
		t.Fatalf("second ApplyIdentityOutbox() error = %v", err)
	}
	if len(paths) != 0 {
		t.Fatalf("applied outbox replayed: %#v", paths)
	}
}

func TestIdentityOutboxPreservesConcurrentExternalEdit(t *testing.T) {
	db := openWorldTestDB(t)
	store := NewStore(db.DB)
	identity := Identity{Dir: filepath.Join(t.TempDir(), "identity")}
	ctx := context.Background()
	if err := store.ApplyOutcome(ctx, "ep_identity_conflict", []Mutation{
		identityWriteMutation(t, "profile.md", "original\n", "episode edit\n"),
	}, "updated identity", OutcomeMeta{}); err != nil {
		t.Fatalf("ApplyOutcome() error = %v", err)
	}
	if err := identity.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(identity.Dir, "profile.md")
	if err := os.WriteFile(target, []byte("external edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := store.ApplyIdentityOutbox(ctx, identity, "ep_identity_conflict")
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("ApplyIdentityOutbox() error = %v, want conflict", err)
	}
	content, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(content) != "external edit\n" {
		t.Fatalf("conflicting identity edit was overwritten: %q", content)
	}
	var state string
	if err := db.QueryRow(`SELECT state FROM world_identity_outbox WHERE episode_id = ?`, "ep_identity_conflict").Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "conflict" {
		t.Fatalf("outbox state = %q, want conflict", state)
	}
}
