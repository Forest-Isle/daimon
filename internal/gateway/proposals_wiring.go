package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/Forest-Isle/daimon/internal/appdir"
	"github.com/Forest-Isle/daimon/internal/attention"
	"github.com/Forest-Isle/daimon/internal/channel"
	"github.com/Forest-Isle/daimon/internal/proposals"
	"github.com/Forest-Isle/daimon/internal/skill"
	"github.com/Forest-Isle/daimon/internal/world"
)

// wireProposals builds the §4.9 anticipation loop's decision + delivery objects.
// The coordinator turns a user's accept/dismiss on a queued proposal into action
// (accept fires the action plan as an autonomous episode; dismiss records an
// anticipation-quality training signal). The deliverer pushes undelivered
// proposals to the proposal-capable channel, resolved lazily at send time since
// channels are registered after Wire(). Both reuse the shared proposals store and
// sleep clock.
func (gw *Gateway) wireProposals(store *proposals.Store, now func() int64) {
	gw.proposals = &proposalCoordinator{
		store:      store,
		governance: gw.toolSub.WorldStore,
		fire: func(ctx context.Context, idem, goal, trigger, class string) error {
			_, err := gw.agent.RunInternalEpisode(ctx, idem, goal, trigger, class)
			return err
		},
		promote: func(ctx context.Context, slug string) error {
			_, err := skill.PromoteDraft(appdir.SkillsStagingDir(), appdir.SkillsDir(), slug)
			return err
		},
		feedback: attention.NewFeedbackStore(gw.db.DB).Record,
		now:      now,
	}
	gw.proposalDeliverer = &proposalDeliverer{
		store: store,
		send:  gw.sendProposal,
		now:   now,
	}
}

// proposalSender resolves the channel that delivers proposals. Addressing is
// deliberately separate: each proposal is routed to its durable owner rather
// than to the first configured Telegram user.
func (gw *Gateway) proposalSender() channel.ProposalSender {
	if ch, ok := gw.channels.Channels()["telegram"]; ok {
		if ps, ok := ch.(channel.ProposalSender); ok {
			return ps
		}
	}
	return nil
}

// proposalTarget maps an owner-aware proposal to its Telegram direct-message
// target. Global proposals use the configured default user; user/session-owned
// proposals must name one of the explicitly allowed Telegram user IDs.
func (gw *Gateway) proposalTarget(userID string) (channel.MessageTarget, error) {
	ids := gw.Config().Telegram.AllowedUserIDs
	if len(ids) == 0 {
		return channel.MessageTarget{}, fmt.Errorf("no Telegram proposal target configured")
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return channel.MessageTarget{
			Channel: "telegram", ChannelID: strconv.FormatInt(ids[0], 10),
		}, nil
	}
	parsed, err := strconv.ParseInt(userID, 10, 64)
	if err != nil {
		return channel.MessageTarget{}, fmt.Errorf("proposal owner %q is not a Telegram user id", userID)
	}
	for _, allowed := range ids {
		if parsed == allowed {
			return channel.MessageTarget{Channel: "telegram", ChannelID: userID}, nil
		}
	}
	return channel.MessageTarget{}, fmt.Errorf("proposal owner %q is not an allowed Telegram user", userID)
}

// sendProposal is the deliverer's send closure: push one proposal to the
// proposal-capable channel. Returns an error (leaving the proposal undelivered
// for next-cycle retry) when no such channel is available.
func (gw *Gateway) sendProposal(ctx context.Context, p proposals.Proposal) error {
	if p.Sensitivity == world.MemorySecret {
		return fmt.Errorf("secret proposals require explicit local review")
	}
	ps := gw.proposalSender()
	if ps == nil {
		return fmt.Errorf("no proposal-capable channel registered")
	}
	target, err := gw.proposalTarget(p.UserID)
	if err != nil {
		return err
	}
	return ps.SendProposal(ctx, target, p.ID, p.Title, p.Body)
}

// deliverProposals pushes any undelivered pending proposals to the user. Called
// after a sleep cycle (which is what creates proposals). Best-effort: a failure
// is logged, and undelivered proposals are retried on the next cycle.
func (gw *Gateway) deliverProposals(ctx context.Context) {
	if gw.proposalDeliverer == nil {
		return
	}
	if err := gw.proposalDeliverer.deliverPending(ctx); err != nil {
		slog.Warn("proposals: delivery cycle failed", "err", err)
	}
}

// registerProposalHandler wires the proposal-capable channel's inline buttons to
// the coordinator. Called at Start, after channels are registered. A tap's
// decision is fire-and-forget (the adapter invokes the handler in a goroutine);
// errors are logged, not surfaced to the user mid-tap.
func (gw *Gateway) registerProposalHandler() {
	if gw.proposals == nil {
		return
	}
	ps := gw.proposalSender()
	if ps == nil {
		return
	}
	ps.SetProposalHandler(func(ctx context.Context, decision channel.ProposalDecision) {
		userID := strings.TrimSpace(decision.UserID)
		if userID == "" {
			slog.Warn("proposals: ignored decision without authenticated principal", "id", decision.ID)
			return
		}
		principal := world.Principal{UserID: userID}
		if gw.sessions != nil && decision.Channel != "" && decision.ChannelID != "" {
			if sess, err := gw.sessions.Get(ctx, decision.Channel, decision.ChannelID); err == nil && sess != nil {
				principal.SessionID = sess.ID
			}
		}
		ctx = world.WithPrincipal(ctx, principal)
		var err error
		if decision.Accept {
			err = gw.proposals.Accept(ctx, decision.ID)
		} else {
			err = gw.proposals.Dismiss(ctx, decision.ID)
		}
		if err != nil {
			slog.Warn("proposals: decision failed", "id", decision.ID,
				"user_id", userID, "accept", decision.Accept, "err", err)
		}
	})
}
