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
	if err := store.Create(u2ctx, Proposal{
		ID: "proposal_forged_source", Title: "forged", SourceCommitment: "commitment_u1",
		Scope: world.MemoryScopeUser, UserID: "u2", CreatedAt: 1,
	}); err == nil {
		t.Fatal("foreign source commitment was attached to a proposal")
	}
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

func TestSecretProposalStoresOnlyProtectedSourceReference(t *testing.T) {
	store := openTestStore(t)
	sensitiveTitle := "renew credential lunar-991"
	sensitiveBody := "the replacement token is cobalt-731"
	if err := store.Create(context.Background(), Proposal{
		ID: "proposal_secret_reference", Title: sensitiveTitle, Body: sensitiveBody,
		ActionPlan: "send cobalt-731 to the provider", CreatedAt: 1,
		Scope: world.MemoryScopeUser, UserID: "u1", Sensitivity: world.MemorySecret,
		SourceKind: "memory_relation", SourceRef: "relation_123",
	}); err != nil {
		t.Fatal(err)
	}
	var title, body, actionPlan, sourceKind, sourceRef string
	if err := store.db.QueryRow(`
		SELECT title, body, action_plan, source_kind, source_ref
		FROM proposals WHERE id = 'proposal_secret_reference'`).Scan(
		&title, &body, &actionPlan, &sourceKind, &sourceRef); err != nil {
		t.Fatal(err)
	}
	if title != protectedProposalTitle || body != protectedProposalBody || actionPlan != "" ||
		sourceKind != "memory_relation" || sourceRef != "relation_123" {
		t.Fatalf("protected proposal title=%q body=%q plan=%q source=%s/%s",
			title, body, actionPlan, sourceKind, sourceRef)
	}
	u1ctx := world.WithPrincipal(context.Background(), world.Principal{UserID: "u1"})
	if pending, err := store.ListPending(u1ctx, 2); err != nil || len(pending) != 0 {
		t.Fatalf("ordinary secret proposal read=%+v err=%v", pending, err)
	}
	secretCtx := world.WithDataAccess(context.Background(), world.DataAccess{
		Principal: world.Principal{UserID: "u1"}, Use: world.UseToolSearch, IncludeSecret: true,
	})
	pending, err := store.ListPending(secretCtx, 2)
	if err != nil || len(pending) != 1 || pending[0].Title != protectedProposalTitle {
		t.Fatalf("explicit secret proposal read=%+v err=%v", pending, err)
	}
	if err := store.Create(context.Background(), Proposal{
		ID: "proposal_secret_no_source", Title: sensitiveTitle, CreatedAt: 1,
		Sensitivity: world.MemorySecret,
	}); err == nil {
		t.Fatal("source-less secret proposal was accepted")
	}
}
