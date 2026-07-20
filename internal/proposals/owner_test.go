package proposals

import (
	"context"
	"testing"

	"github.com/Forest-Isle/daimon/internal/world"
)

func TestProposalInheritsCommitmentOwnerAndRejectsForeignDecision(t *testing.T) {
	store := openTestStore(t)
	db := store.db
	if _, err := db.Exec(`
		INSERT INTO commitments
			(id, kind, title, state, scope, user_id, session_id, sensitivity, revision)
		VALUES ('commitment_u1', 'project', 'ship', 'active', 'user', 'u1', '', 'private', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(context.Background(), Proposal{
		ID: "proposal_u1", Title: "prepare", SourceCommitment: "commitment_u1", CreatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	u1ctx := world.WithPrincipal(context.Background(), world.Principal{UserID: "u1"})
	u2ctx := world.WithPrincipal(context.Background(), world.Principal{UserID: "u2"})
	u1, err := store.ListPending(u1ctx, 2)
	if err != nil || len(u1) != 1 || u1[0].Scope != world.MemoryScopeUser || u1[0].UserID != "u1" || u1[0].Sensitivity != world.MemoryPrivate {
		t.Fatalf("u1 proposals=%+v err=%v", u1, err)
	}
	if u2, err := store.ListPending(u2ctx, 2); err != nil || len(u2) != 0 {
		t.Fatalf("u2 proposals=%+v err=%v", u2, err)
	}
	if err := store.Decide(u2ctx, "proposal_u1", StateAccepted, 3); err == nil {
		t.Fatal("foreign owner decided proposal")
	}
	if err := store.Decide(u1ctx, "proposal_u1", StateAccepted, 3); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(u1ctx, "proposal_u1")
	if err != nil || got.State != StateAccepted || got.Revision != 2 {
		t.Fatalf("proposal=%+v err=%v", got, err)
	}
	var changes int
	if err := db.QueryRow(`SELECT COUNT(*) FROM world_changes WHERE aggregate_kind='proposal' AND aggregate_id='proposal_u1'`).Scan(&changes); err != nil {
		t.Fatal(err)
	}
	if changes != 2 {
		t.Fatalf("proposal change rows=%d", changes)
	}
}
