package gateway

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Forest-Isle/daimon/internal/attention"
	"github.com/Forest-Isle/daimon/internal/channel"
	"github.com/Forest-Isle/daimon/internal/config"
	"github.com/Forest-Isle/daimon/internal/proposals"
	"github.com/Forest-Isle/daimon/internal/store"
	"github.com/Forest-Isle/daimon/internal/world"
)

// fakeProposalChannel implements channel.Channel + channel.ProposalSender so the
// delivery/decision wiring can be exercised without a live Telegram bot.
type fakeProposalChannel struct {
	sent    []sentProposal
	handler channel.ProposalDecisionHandler
}

type sentProposal struct {
	id     string
	target channel.MessageTarget
}

func (f *fakeProposalChannel) Name() string                                        { return "telegram" }
func (f *fakeProposalChannel) Start(context.Context, channel.InboundHandler) error { return nil }
func (f *fakeProposalChannel) Send(context.Context, channel.OutboundMessage) error { return nil }
func (f *fakeProposalChannel) SendStreaming(context.Context, channel.MessageTarget) (channel.StreamUpdater, error) {
	return nil, nil
}
func (f *fakeProposalChannel) Stop(context.Context) error { return nil }
func (f *fakeProposalChannel) SendProposal(_ context.Context, target channel.MessageTarget, id, _, _ string) error {
	f.sent = append(f.sent, sentProposal{id: id, target: target})
	return nil
}
func (f *fakeProposalChannel) SetProposalHandler(h channel.ProposalDecisionHandler) {
	f.handler = h
}

// TestProposalsDeliverAndDecideWiring proves the slice-3 glue end to end: a queued
// proposal is delivered through the proposal-capable channel and marked delivered;
// the registered handler routes a tap to the coordinator, firing the action plan.
func TestProposalsDeliverAndDecideWiring(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "wiring.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ps := proposals.NewStore(db.DB)
	ctx := context.Background()
	if err := ps.Create(ctx, proposals.Proposal{ID: "p1", Title: "prep", ActionPlan: "go", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}

	fake := &fakeProposalChannel{}
	var fired []string
	gw := &Gateway{
		channels: &ChannelSubsystem{channels: map[string]channel.Channel{"telegram": fake}},
		config: &ConfigSubsystem{cfg: &config.Config{
			Telegram: config.TelegramConfig{AllowedUserIDs: []int64{1001}},
		}},
		proposals: &proposalCoordinator{
			store: ps,
			fire: func(_ context.Context, idem, goal, _, class string) error {
				fired = append(fired, idem+"|"+goal+"|"+class)
				return nil
			},
			feedback: func(context.Context, attention.Feedback) error { return nil },
			now:      func() int64 { return 1000 },
		},
	}
	gw.proposalDeliverer = &proposalDeliverer{store: ps, send: gw.sendProposal, now: func() int64 { return 1000 }}

	// Delivery pushes the proposal through the channel and marks it delivered.
	gw.deliverProposals(ctx)
	if len(fake.sent) != 1 || fake.sent[0].id != "p1" || fake.sent[0].target.ChannelID != "1001" {
		t.Fatalf("expected p1 delivered once, got %v", fake.sent)
	}
	if undel, _ := ps.ListUndelivered(ctx, 2000); len(undel) != 0 {
		t.Fatalf("delivered proposal must be marked, got %v", undel)
	}

	// A second cycle delivers nothing more.
	gw.deliverProposals(ctx)
	if len(fake.sent) != 1 {
		t.Fatalf("delivered proposal must not be re-pushed, got %v", fake.sent)
	}

	// Registration wires the channel's inline buttons to the coordinator.
	gw.registerProposalHandler()
	if fake.handler == nil {
		t.Fatal("registerProposalHandler did not set the channel handler")
	}

	// A tap routes to the coordinator: accept fires the action plan as an episode.
	fake.handler(ctx, channel.ProposalDecision{
		ID: "p1", Accept: true, Channel: "telegram", ChannelID: "1001", UserID: "1001",
	})
	if len(fired) != 1 || fired[0] != "p1|go|proposal" {
		t.Fatalf("accept tap must fire the action plan, got %v", fired)
	}
}

func TestProposalsRouteAndDecideWithinOwner(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "owner-wiring.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ps := proposals.NewStore(db.DB)
	u1ctx := world.WithPrincipal(context.Background(), world.Principal{UserID: "1001"})
	if err := ps.Create(u1ctx, proposals.Proposal{
		ID: "p-u1", Title: "private", Sensitivity: world.MemoryPrivate, CreatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}

	fake := &fakeProposalChannel{}
	gw := &Gateway{
		channels: &ChannelSubsystem{channels: map[string]channel.Channel{"telegram": fake}},
		config: &ConfigSubsystem{cfg: &config.Config{
			Telegram: config.TelegramConfig{AllowedUserIDs: []int64{1001, 2002}},
		}},
		proposals: &proposalCoordinator{store: ps, now: func() int64 { return 1000 }},
	}
	gw.proposalDeliverer = &proposalDeliverer{store: ps, send: gw.sendProposal, now: func() int64 { return 1000 }}
	gw.deliverProposals(context.Background())
	if len(fake.sent) != 1 || fake.sent[0].target.ChannelID != "1001" {
		t.Fatalf("owner proposal routed to wrong target: %+v", fake.sent)
	}

	gw.registerProposalHandler()
	if fake.handler == nil {
		t.Fatal("proposal handler not registered")
	}
	// A different allowed Telegram user can see neither nor decide u1's proposal.
	fake.handler(context.Background(), channel.ProposalDecision{
		ID: "p-u1", Accept: true, Channel: "telegram", ChannelID: "2002", UserID: "2002",
	})
	got, err := ps.Get(u1ctx, "p-u1")
	if err != nil || got.State != proposals.StatePending {
		t.Fatalf("foreign decision changed proposal: proposal=%+v err=%v", got, err)
	}

	fake.handler(context.Background(), channel.ProposalDecision{
		ID: "p-u1", Accept: true, Channel: "telegram", ChannelID: "1001", UserID: "1001",
	})
	got, err = ps.Get(u1ctx, "p-u1")
	if err != nil || got.State != proposals.StateAccepted {
		t.Fatalf("owner decision was not applied: proposal=%+v err=%v", got, err)
	}
}

// TestSendProposalNoChannel asserts delivery degrades safely when no
// proposal-capable channel is registered (e.g. Telegram disabled): the send
// errors so the deliverer leaves the proposal undelivered for a later cycle.
func TestSendProposalNoChannel(t *testing.T) {
	gw := &Gateway{
		channels: &ChannelSubsystem{channels: map[string]channel.Channel{}},
		config:   &ConfigSubsystem{cfg: &config.Config{}},
	}
	if err := gw.sendProposal(context.Background(), proposals.Proposal{ID: "p1"}); err == nil {
		t.Fatal("sendProposal must error when no proposal-capable channel exists")
	}
}

func TestSendProposalNeverAutoDeliversSecret(t *testing.T) {
	fake := &fakeProposalChannel{}
	gw := &Gateway{
		channels: &ChannelSubsystem{channels: map[string]channel.Channel{"telegram": fake}},
		config: &ConfigSubsystem{cfg: &config.Config{
			Telegram: config.TelegramConfig{AllowedUserIDs: []int64{1001}},
		}},
	}
	if err := gw.sendProposal(context.Background(), proposals.Proposal{
		ID: "secret", UserID: "1001", Sensitivity: world.MemorySecret,
	}); err == nil {
		t.Fatal("secret proposal must require explicit local review")
	}
	if len(fake.sent) != 0 {
		t.Fatalf("secret proposal was sent: %+v", fake.sent)
	}
}
