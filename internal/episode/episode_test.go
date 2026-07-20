package episode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/mind"
	"github.com/Forest-Isle/daimon/internal/store"
	"github.com/Forest-Isle/daimon/internal/tool"
	"github.com/Forest-Isle/daimon/internal/world"
)

type providerResponse struct {
	text      string
	toolCalls []mind.ToolUseBlock
	usage     mind.Usage
	err       error
}

type episodeTestProvider struct {
	streams  []providerResponse
	complete providerResponse
	requests []mind.CompletionRequest
}

func (p *episodeTestProvider) Complete(_ context.Context, req mind.CompletionRequest) (*mind.CompletionResponse, error) {
	p.requests = append(p.requests, req)
	if p.complete.err != nil {
		return nil, p.complete.err
	}
	return &mind.CompletionResponse{Text: p.complete.text, ToolCalls: p.complete.toolCalls, Usage: p.complete.usage}, nil
}

func (p *episodeTestProvider) Capabilities() mind.Caps { return mind.Caps{} }

func (p *episodeTestProvider) Stream(_ context.Context, req mind.CompletionRequest) (mind.StreamIterator, error) {
	p.requests = append(p.requests, req)
	if len(p.streams) == 0 {
		return &episodeTestStream{response: providerResponse{text: "done"}}, nil
	}
	resp := p.streams[0]
	p.streams = p.streams[1:]
	if resp.err != nil {
		return nil, resp.err
	}
	return &episodeTestStream{response: resp}, nil
}

type episodeTestStream struct {
	response providerResponse
	done     bool
}

func (s *episodeTestStream) Next() (mind.StreamDelta, error) {
	if s.done {
		return mind.StreamDelta{Done: true}, nil
	}
	s.done = true
	if s.response.err != nil {
		return mind.StreamDelta{}, s.response.err
	}
	return mind.StreamDelta{
		Text:       s.response.text,
		ToolCalls:  s.response.toolCalls,
		Done:       true,
		StopReason: mind.StopToolUse,
		Usage:      s.response.usage,
	}, nil
}

func (s *episodeTestStream) Close() {}

func openEpisodeWorldTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "episode.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func testRunner(t *testing.T, p mind.Provider) (*Runner, *world.Store) {
	t.Helper()
	db := openEpisodeWorldTestDB(t)
	ws := world.NewStore(db.DB)
	id := &world.Identity{Dir: t.TempDir()}
	return NewRunner(p, ws, id, nil), ws
}

// countingInvoke records tool invocations and returns a fixed output.
func countingInvoke(counter *atomic.Int32) agent.ToolInvokeFunc {
	return func(_ context.Context, _ int, _ mind.ToolUseBlock) (string, bool) {
		counter.Add(1)
		return "counted", false
	}
}

func closeCall(input string) mind.ToolUseBlock {
	return mind.ToolUseBlock{ID: "close_1", Name: episodeCloseToolName, Input: input}
}

func chatRequest(goal, text string) agent.CognitiveRequest {
	return agent.CognitiveRequest{
		SessionID:  "sess_test",
		Goal:       goal,
		Trigger:    text,
		Transcript: []mind.CompletionMessage{{Role: "user", Content: text}},
	}
}

func TestExecuteBasicHappyPath(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{{
		text:      "Here is your answer.",
		toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"Handled request.","value_created_usd":8.0}`)},
	}}}
	runner, ws := testRunner(t, provider)

	out, err := runner.Execute(context.Background(), chatRequest("Handle request", "hello"))
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if out.Status != "done" {
		t.Fatalf("status = %q, want done", out.Status)
	}
	if out.Reply != "Here is your answer." {
		t.Fatalf("reply = %q, want assistant text", out.Reply)
	}
	journal, err := ws.ListJournal(context.Background(), "", 10)
	if err != nil {
		t.Fatalf("ListJournal() error = %v", err)
	}
	if len(journal) != 1 || journal[0].Summary != "Handled request." {
		t.Fatalf("journal = %#v", journal)
	}
	values, err := ws.OutcomeValueForEpisodes(context.Background(), []string{journal[0].EpisodeID})
	if err != nil {
		t.Fatalf("OutcomeValueForEpisodes: %v", err)
	}
	if values[journal[0].EpisodeID] != 8.0 {
		t.Fatalf("value_created_usd = %v, want 8.0", values[journal[0].EpisodeID])
	}
}

// TestExecuteIdempotentReplaySkip verifies CF2: when a CognitiveRequest carries a
// deterministic EpisodeID whose outcome already committed, a re-delivery skips
// without re-running the model (heart's at-least-once replay must not double-run).
func TestExecuteIdempotentReplaySkip(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{{
		text:      "done work",
		toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"did the thing"}`)},
	}}}
	runner, ws := testRunner(t, provider)

	req := chatRequest("Handle event", "trigger")
	req.EpisodeID = "evt-dedup-1"

	// First delivery: runs and commits an outcome.
	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("first Execute: %v", err)
	}
	callsAfterFirst := len(provider.requests)
	if callsAfterFirst == 0 {
		t.Fatal("provider should have been called on first delivery")
	}

	// Second delivery of the same event id (at-least-once replay): must skip.
	out, err := runner.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("second Execute: %v", err)
	}
	if len(provider.requests) != callsAfterFirst {
		t.Fatalf("idempotent replay re-ran the provider: %d calls (want %d)", len(provider.requests), callsAfterFirst)
	}
	if !strings.Contains(out.Summary, "already handled") {
		t.Fatalf("expected idempotent-skip summary, got %q", out.Summary)
	}
	journal, err := ws.ListJournal(context.Background(), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := 0
	for _, e := range journal {
		if e.Kind == "outcome" {
			outcomes++
		}
	}
	if outcomes != 1 {
		t.Fatalf("expected exactly 1 outcome row after replay, got %d", outcomes)
	}
}

func TestExecuteIdempotentReplayFlushesPendingIdentityOutbox(t *testing.T) {
	db := openEpisodeWorldTestDB(t)
	ws := world.NewStore(db.DB)
	identity := &world.Identity{Dir: filepath.Join(t.TempDir(), "identity")}
	provider := &episodeTestProvider{}
	runner := NewRunner(provider, ws, identity, nil)
	content := "durable after replay\n"
	body, err := json.Marshal(world.IdentityWriteIntent{
		Content:      content,
		ExpectedHash: world.IdentityContentHash(""),
		ContentHash:  world.IdentityContentHash(content),
	})
	if err != nil {
		t.Fatal(err)
	}
	const episodeID = "evt-identity-replay"
	if err := ws.ApplyOutcome(context.Background(), episodeID, []world.Mutation{{
		Op: "identity.write", Target: "profile.md", Body: body,
	}}, "identity committed", world.OutcomeMeta{}); err != nil {
		t.Fatal(err)
	}

	req := chatRequest("remember", "remember")
	req.EpisodeID = episodeID
	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(provider.requests) != 0 {
		t.Fatalf("idempotent replay called provider %d times", len(provider.requests))
	}
	got, err := os.ReadFile(filepath.Join(identity.Dir, "profile.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != content {
		t.Fatalf("identity content = %q, want %q", got, content)
	}
}

func TestExecuteMaxIterationsSalvage(t *testing.T) {
	streams := make([]providerResponse, defaultMaxIterations)
	for i := range streams {
		streams[i] = providerResponse{text: "I am blocked waiting for credentials."}
	}
	provider := &episodeTestProvider{streams: streams, complete: providerResponse{text: "not json"}}
	runner, _ := testRunner(t, provider)

	out, err := runner.Execute(context.Background(), chatRequest("Deploy service", "deploy now"))
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if out.Status != "blocked" {
		t.Fatalf("status = %q, want blocked", out.Status)
	}
	if !strings.Contains(out.Summary, "Deploy service") {
		t.Fatalf("summary = %q, want goal context", out.Summary)
	}
}

func TestExecuteStreamError(t *testing.T) {
	streamErr := errors.New("stream failed")
	provider := &episodeTestProvider{streams: []providerResponse{{err: streamErr}}}
	runner, ws := testRunner(t, provider)

	req := chatRequest("", "hi")
	req.EpisodeID = "evt-streamfail-1"
	out, err := runner.Execute(context.Background(), req)
	if err == nil {
		t.Fatal("Execute() error = nil, want stream error")
	}
	if out.Status != "failed" {
		t.Fatalf("status = %q, want failed", out.Status)
	}

	// CF4 / invariant #3 (交账强制): a provider error mid-episode must still leave a
	// durable Outcome in the world, not vanish without a trace.
	journal, jerr := ws.ListJournal(context.Background(), "", 10)
	if jerr != nil {
		t.Fatalf("ListJournal: %v", jerr)
	}
	found := false
	for _, e := range journal {
		if e.ID == "journal_outcome_evt-streamfail-1" && e.Kind == "outcome" {
			found = true
			if !strings.Contains(e.Summary, "stream error") {
				t.Fatalf("outcome summary should record the failure, got %q", e.Summary)
			}
		}
	}
	if !found {
		t.Fatalf("stream-error episode left no outcome journal: %#v", journal)
	}
}

// TestParseOutcomeRejectsInvalidStatus verifies invariant #3 (schema-validated
// Outcome): episode_close must declare a status in the enum, so an out-of-enum
// value is rejected (forcing the model to retry) rather than silently propagated
// into the journal.
func TestParseOutcomeRejectsInvalidStatus(t *testing.T) {
	for _, status := range []string{"success", "partial", "DONE", "", "complete"} {
		raw := `{"status":"` + status + `","summary":"ok"}`
		if _, err := parseOutcome(raw); err == nil {
			t.Fatalf("parseOutcome accepted invalid status %q", status)
		}
	}
	for _, status := range []string{"done", "blocked", "handed_off", " done "} {
		raw := `{"status":"` + status + `","summary":"ok"}`
		out, err := parseOutcome(raw)
		if err != nil {
			t.Fatalf("parseOutcome rejected valid status %q: %v", status, err)
		}
		if out.Status != strings.TrimSpace(status) {
			t.Fatalf("status = %q, want trimmed %q", out.Status, strings.TrimSpace(status))
		}
	}
}

// TestExecuteWorldWriteFailureStillRecordsTrace verifies invariant #3 (交账强制):
// a malformed WorldWrite makes ApplyOutcome's transaction roll back, which would
// otherwise erase the episode's journal trace too. The runner must re-record the
// outcome with no writes so the episode is accounted for rather than vanishing.
func TestExecuteWorldWriteFailureStillRecordsTrace(t *testing.T) {
	bad := `{"status":"done","summary":"did work","world_writes":[{"op":"bogus.op","target":"x","body":{}}]}`
	provider := &episodeTestProvider{streams: []providerResponse{{
		text:      "working",
		toolCalls: []mind.ToolUseBlock{closeCall(bad)},
	}}}
	runner, ws := testRunner(t, provider)

	req := chatRequest("Do a thing", "go")
	req.EpisodeID = "evt-badwrite-1"
	out, err := runner.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if out.Status != "failed" {
		t.Fatalf("status = %q, want failed", out.Status)
	}

	journal, jerr := ws.ListJournal(context.Background(), "", 10)
	if jerr != nil {
		t.Fatalf("ListJournal: %v", jerr)
	}
	found := false
	for _, e := range journal {
		if e.ID == "journal_outcome_evt-badwrite-1" && e.Kind == "outcome" {
			found = true
			if !strings.Contains(e.Summary, "world write failed") {
				t.Fatalf("outcome summary should note the write failure, got %q", e.Summary)
			}
		}
	}
	if !found {
		t.Fatalf("bad-write episode left no outcome journal: %#v", journal)
	}
}

func TestExecuteSecretWorldWriteFailureKeepsFallbackOutcomeSecret(t *testing.T) {
	db := openEpisodeWorldTestDB(t)
	ws := world.NewStore(db.DB)
	provider, err := world.NewStaticSecretKeyProvider("episode-secret", map[string][]byte{
		"episode-secret": bytes.Repeat([]byte{0x61}, 32),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.ConfigureSecretStorage(context.Background(), provider); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ws.Remember(context.Background(), world.MemoryRecord{
		ID: "failed-secret-memory", Scope: world.MemoryScopeUser, UserID: "u1",
		Content: "vault phrase cobalt-884", Sensitivity: world.MemorySecret,
	}); err != nil {
		t.Fatal(err)
	}
	closeBody, err := json.Marshal(Outcome{
		Status: "done", Summary: "processed vault phrase cobalt-884",
		WorldWrites: []world.Mutation{
			{Op: "memory.forget", Target: "failed-secret-memory", ExpectedRevision: 1},
			{Op: "bogus.op"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	runner := NewRunner(&episodeTestProvider{streams: []providerResponse{{
		text: "working", toolCalls: []mind.ToolUseBlock{closeCall(string(closeBody))},
	}}}, ws, &world.Identity{Dir: t.TempDir()}, nil)
	req := chatRequest("Store a secret", "remember this secret")
	req.UserID = "u1"
	req.EpisodeID = "evt-secret-badwrite"
	out, err := runner.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if out.Status != "failed" {
		t.Fatalf("status = %q, want failed", out.Status)
	}

	var sensitivity world.MemorySensitivity
	var summary, detail string
	var payload []byte
	if err := db.QueryRow(`
		SELECT sensitivity, summary, detail, encrypted_payload
		FROM journal WHERE id = 'journal_outcome_evt-secret-badwrite'`).Scan(
		&sensitivity, &summary, &detail, &payload); err != nil {
		t.Fatal(err)
	}
	if sensitivity != world.MemorySecret || summary != "" || detail != "" || len(payload) == 0 {
		t.Fatalf("fallback outcome leaked: sensitivity=%q summary=%q detail=%q payload=%d",
			sensitivity, summary, detail, len(payload))
	}
	ordinary := world.WithPrincipal(context.Background(), world.Principal{UserID: "u1"})
	if entries, err := ws.ListJournal(ordinary, "", 10); err != nil || len(entries) != 0 {
		t.Fatalf("ordinary read exposed secret fallback: entries=%+v err=%v", entries, err)
	}
	secretCtx := world.WithDataAccess(context.Background(), world.DataAccess{
		Principal: world.Principal{UserID: "u1"}, Use: world.UseToolSearch, IncludeSecret: true,
	})
	entries, err := ws.ListJournal(secretCtx, "", 10)
	if err != nil || len(entries) != 1 || !strings.Contains(entries[0].Summary, "cobalt-884") {
		t.Fatalf("explicit secret read entries=%+v err=%v", entries, err)
	}
}

func TestCloseCommitsStagedToolMutationsAtomically(t *testing.T) {
	runner, ws := testRunner(t, &episodeTestProvider{})
	body, err := json.Marshal(world.Commitment{
		ID: "commit_staged", Kind: "project", Title: "Commit with episode", State: "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	buffer := &tool.WorldMutationBuffer{}
	buffer.Stage(world.Mutation{Op: "commitment.create", Body: body})
	ctx := tool.WithWorldMutationBuffer(context.Background(), buffer)

	out := runner.close(ctx, chatRequest("commit memory", "commit memory"), "ep_staged", Outcome{
		Status: "done", Summary: "committed staged memory",
	}, "", 0, 0)
	if out.Status != "done" {
		t.Fatalf("close status = %q, summary=%q", out.Status, out.Summary)
	}
	commitments, err := ws.ListCommitments(context.Background(), []string{"active"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(commitments) != 1 || commitments[0].ID != "commit_staged" || commitments[0].SourceEpisode != "ep_staged" {
		t.Fatalf("committed staged mutations = %#v", commitments)
	}
}

func TestCloseFlushesCommittedIdentityOutbox(t *testing.T) {
	db := openEpisodeWorldTestDB(t)
	ws := world.NewStore(db.DB)
	identity := &world.Identity{Dir: filepath.Join(t.TempDir(), "identity")}
	runner := NewRunner(&episodeTestProvider{}, ws, identity, nil)
	intent := world.IdentityWriteIntent{
		Content:      "prefers deterministic memory\n",
		ExpectedHash: world.IdentityContentHash(""),
		ContentHash:  world.IdentityContentHash("prefers deterministic memory\n"),
	}
	body, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	buffer := &tool.WorldMutationBuffer{}
	buffer.Stage(world.Mutation{Op: "identity.write", Target: "preferences/memory.md", Body: body})
	ctx := tool.WithWorldMutationBuffer(context.Background(), buffer)

	out := runner.close(ctx, chatRequest("remember preference", "remember preference"), "ep_identity_flush", Outcome{
		Status: "done", Summary: "updated identity",
	}, "", 0, 0)
	if out.Status != "done" {
		t.Fatalf("close status = %q, summary=%q", out.Status, out.Summary)
	}
	content, err := os.ReadFile(filepath.Join(identity.Dir, "preferences", "memory.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != intent.Content {
		t.Fatalf("identity content = %q, want %q", content, intent.Content)
	}
}

func TestCloseRollsBackStagedToolMutationsWithInvalidOutcomeWrite(t *testing.T) {
	runner, ws := testRunner(t, &episodeTestProvider{})
	body, err := json.Marshal(world.Commitment{
		ID: "commit_rollback_staged", Kind: "project", Title: "Must roll back", State: "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	buffer := &tool.WorldMutationBuffer{}
	buffer.Stage(world.Mutation{Op: "commitment.create", Body: body})
	ctx := tool.WithWorldMutationBuffer(context.Background(), buffer)

	out := runner.close(ctx, chatRequest("fail atomically", "fail atomically"), "ep_staged_failure", Outcome{
		Status:      "done",
		Summary:     "invalid close",
		WorldWrites: []world.Mutation{{Op: "bogus.op"}},
	}, "", 0, 0)
	if out.Status != "failed" {
		t.Fatalf("close status = %q, summary=%q", out.Status, out.Summary)
	}
	commitments, err := ws.ListCommitments(context.Background(), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(commitments) != 0 {
		t.Fatalf("staged mutation escaped rollback: %#v", commitments)
	}
}

// TestExecuteAutoClosesNoToolConversationalTurn verifies the implicit-close path:
// a pure conversational answer (text, no tool, no episode_close) closes in a single
// model round-trip — no reminder, no second turn — and records a clean auto-closed
// outcome (not salvaged).
func TestExecuteAutoClosesNoToolConversationalTurn(t *testing.T) {
	const answer = "我是 Daimon，可以帮你写代码、跑命令、管理记忆。"
	provider := &episodeTestProvider{streams: []providerResponse{
		{text: answer}, // conversational answer, no tool, no episode_close
		// Provided to prove it is never consumed (no second round-trip).
		{text: "should-not-be-used", toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"unused"}`)}},
	}}
	runner, ws := testRunner(t, provider)

	req := chatRequest("Answer the user", "你有什么功能")
	req.EpisodeID = "evt-autoclose-1"
	out, err := runner.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if out.Status != "done" {
		t.Fatalf("status = %q, want done", out.Status)
	}
	if out.Reply != answer {
		t.Fatalf("reply = %q, want %q", out.Reply, answer)
	}
	if len(provider.requests) != 1 {
		t.Fatalf("provider requests = %d, want 1 (implicit close, no reminder round-trip)", len(provider.requests))
	}

	journal, err := ws.ListJournal(context.Background(), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	var detail string
	found := false
	for _, e := range journal {
		if e.ID == "journal_outcome_evt-autoclose-1" && e.Kind == "outcome" {
			found, detail = true, e.Detail
		}
	}
	if !found {
		t.Fatalf("auto-closed episode left no outcome journal: %#v", journal)
	}
	if detail != "auto_closed=true" {
		t.Fatalf("outcome detail = %q, want auto_closed=true", detail)
	}
	if q := world.ClassifyOutcome(detail, ""); q != world.OutcomeClean {
		t.Fatalf("auto-closed outcome must classify as clean (counts toward ROI/health), got %v", q)
	}
	if !world.IsAutoClosed(detail) {
		t.Fatal("IsAutoClosed should be true for an auto-closed outcome (distill skips it)")
	}
}

// TestExecuteReplyKeepsAnswerAfterCloseReminder verifies that for a working episode
// (one that invoked a tool, so implicit close does not apply) the throwaway
// acknowledgement the model emits in the reminder-induced close turn does not
// clobber the substantive answer it gave in a prior turn.
func TestExecuteReplyKeepsAnswerAfterCloseReminder(t *testing.T) {
	const answer = "Found it: the config lives in internal/gateway."
	var calls atomic.Int32
	provider := &episodeTestProvider{streams: []providerResponse{
		// A tool turn makes this a working episode → not eligible for implicit close.
		{text: "Let me search.", toolCalls: []mind.ToolUseBlock{{ID: "c1", Name: "search", Input: `{}`}}},
		// A complete text answer without episode_close → triggers the reminder.
		{text: answer},
		// The reminder-induced turn replies with throwaway filler alongside the close.
		{text: "你说得对，让我现在关闭这个对话。", toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"Located the config."}`)}},
	}}
	runner, _ := testRunner(t, provider)

	req := chatRequest("Find the config", "where is the config")
	req.Invoke = countingInvoke(&calls)
	out, err := runner.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if out.Reply != answer {
		t.Fatalf("reply = %q, want the substantive answer %q (not the close filler)", out.Reply, answer)
	}
}

func TestExecuteToolDispatchBeforeClose(t *testing.T) {
	var calls atomic.Int32
	provider := &episodeTestProvider{streams: []providerResponse{
		{
			text:      "using a tool",
			toolCalls: []mind.ToolUseBlock{{ID: "call_1", Name: "count_tool", Input: `{}`}},
		},
		{
			text:      "closing",
			toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"Tool dispatched."}`)},
		},
	}}
	runner, _ := testRunner(t, provider)

	req := chatRequest("Use a tool", "use tool")
	req.Invoke = countingInvoke(&calls)
	out, err := runner.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if out.Status != "done" {
		t.Fatalf("status = %q, want done", out.Status)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("tool invocations = %d, want 1", got)
	}
}

type captureRecorder struct {
	costs []EpisodeCost
}

func (c *captureRecorder) RecordEpisodeCost(_ context.Context, e EpisodeCost) error {
	c.costs = append(c.costs, e)
	return nil
}

// TestExecuteRecordsCost verifies the §4.11 economy hook: a completed episode
// records one cost row carrying the tokens it consumed plus model/provider/id.
func TestExecuteRecordsCost(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{{
		text:      "answer",
		toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"Handled."}`)},
		usage:     mind.Usage{InputTokens: 100, OutputTokens: 40, CacheReadTokens: 25},
	}}}
	runner, _ := testRunner(t, provider)
	rec := &captureRecorder{}
	runner.SetCostRecorder(rec)

	req := chatRequest("Handle request", "hello")
	req.Model = "claude-x"
	req.Provider = "claude"
	req.ActivityClass = "chat"
	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(rec.costs) != 1 {
		t.Fatalf("want 1 cost row, got %d", len(rec.costs))
	}
	c := rec.costs[0]
	if want := (mind.Usage{InputTokens: 100, OutputTokens: 40, CacheReadTokens: 25}); c.Usage != want {
		t.Fatalf("usage = %+v, want %+v", c.Usage, want)
	}
	if c.Model != "claude-x" || c.Provider != "claude" || c.EpisodeID == "" {
		t.Fatalf("cost meta = %+v", c)
	}
	if c.ActivityClass != "chat" {
		t.Fatalf("activity class not recorded: got %q", c.ActivityClass)
	}
}

// TestExecuteAccumulatesCostAcrossCalls verifies the per-episode total sums the
// usage of every provider call (a tool-dispatch turn plus the closing turn).
func TestExecuteAccumulatesCostAcrossCalls(t *testing.T) {
	var calls atomic.Int32
	provider := &episodeTestProvider{streams: []providerResponse{
		{text: "using a tool", toolCalls: []mind.ToolUseBlock{{ID: "call_1", Name: "count_tool", Input: `{}`}}, usage: mind.Usage{InputTokens: 50, OutputTokens: 10}},
		{text: "closing", toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"Tool dispatched."}`)}, usage: mind.Usage{InputTokens: 30, OutputTokens: 5}},
	}}
	runner, _ := testRunner(t, provider)
	rec := &captureRecorder{}
	runner.SetCostRecorder(rec)

	req := chatRequest("Use a tool", "use tool")
	req.Invoke = countingInvoke(&calls)
	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(rec.costs) != 1 {
		t.Fatalf("want 1 cost row, got %d", len(rec.costs))
	}
	if want := (mind.Usage{InputTokens: 80, OutputTokens: 15}); rec.costs[0].Usage != want {
		t.Fatalf("accumulated usage = %+v, want %+v", rec.costs[0].Usage, want)
	}
}

// TestExecuteSkipsCostWhenZeroUsage verifies the guard: an episode whose provider
// reported no usage records no cost row (zero is "unknown", not a real $0 episode).
func TestExecuteSkipsCostWhenZeroUsage(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{{
		toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"Handled."}`)},
	}}}
	runner, _ := testRunner(t, provider)
	rec := &captureRecorder{}
	runner.SetCostRecorder(rec)
	if _, err := runner.Execute(context.Background(), chatRequest("g", "hi")); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(rec.costs) != 0 {
		t.Fatalf("zero-usage episode must record no cost, got %d", len(rec.costs))
	}
}

// TestExecuteSkipsCostOnIdempotentReplay verifies an at-least-once re-delivery
// (which skips before any provider call) does not double-charge the ledger.
func TestExecuteSkipsCostOnIdempotentReplay(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{{
		toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"did it"}`)},
		usage:     mind.Usage{InputTokens: 10, OutputTokens: 2},
	}}}
	runner, _ := testRunner(t, provider)
	rec := &captureRecorder{}
	runner.SetCostRecorder(rec)

	req := chatRequest("Handle", "trigger")
	req.EpisodeID = "evt-cost-dedup"
	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("second: %v", err)
	}
	if len(rec.costs) != 1 {
		t.Fatalf("replay must not record a second cost row, got %d", len(rec.costs))
	}
}

// TestExecutePanicInToolDispatchStillRecordsTrace verifies invariant #3 (交账强制):
// a tool dispatch that panics must not let the episode vanish without a journal
// trace — the runner recovers, records a failed outcome, and surfaces the panic.
func TestExecutePanicInToolDispatchStillRecordsTrace(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{{
		text:      "using a tool",
		toolCalls: []mind.ToolUseBlock{{ID: "call_1", Name: "boom", Input: `{}`}},
	}}}
	runner, ws := testRunner(t, provider)

	req := chatRequest("Use a tool", "use tool")
	req.EpisodeID = "evt-panic-1"
	req.Invoke = func(_ context.Context, _ int, _ mind.ToolUseBlock) (string, bool) {
		panic("tool exploded")
	}

	out, err := runner.Execute(context.Background(), req)
	if err == nil {
		t.Fatal("a panicking tool dispatch must surface as an error")
	}
	if out.Status != "failed" {
		t.Fatalf("status = %q, want failed", out.Status)
	}

	journal, jerr := ws.ListJournal(context.Background(), "", 10)
	if jerr != nil {
		t.Fatalf("ListJournal: %v", jerr)
	}
	found := false
	for _, e := range journal {
		if e.ID == "journal_outcome_evt-panic-1" && e.Kind == "outcome" {
			found = true
		}
	}
	if !found {
		t.Fatalf("panicked episode left no outcome journal: %#v", journal)
	}
}

// TestExecuteRecordsToolFailuresInOutcomeDetail verifies the J11 clean-execution
// signal: an episode whose tool call returns an error stamps "tool_failures=N" on
// the outcome journal detail (the conservative distill-candidacy proxy).
func TestExecuteRecordsToolFailuresInOutcomeDetail(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{
		{text: "trying a tool", toolCalls: []mind.ToolUseBlock{{ID: "call_1", Name: "flaky_tool", Input: `{}`}}},
		{text: "closing", toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"Recovered after a tool error."}`)}},
	}}
	runner, ws := testRunner(t, provider)

	req := chatRequest("Use a flaky tool", "go")
	req.EpisodeID = "evt-toolfail-1"
	req.Invoke = func(_ context.Context, _ int, _ mind.ToolUseBlock) (string, bool) {
		return "tool error: connection refused", true // isError
	}

	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	journal, jerr := ws.ListJournal(context.Background(), "", 10)
	if jerr != nil {
		t.Fatalf("ListJournal: %v", jerr)
	}
	var detail string
	for _, e := range journal {
		if e.ID == "journal_outcome_evt-toolfail-1" && e.Kind == "outcome" {
			detail = e.Detail
		}
	}
	if detail != "tool_failures=1" {
		t.Fatalf("outcome detail = %q, want tool_failures=1", detail)
	}
}

// TestExecuteRecordsUnverifiedActionsInOutcomeDetail verifies the J12 keystone: an
// episode that took a governed action which was NOT verified stamps
// "unverified_actions=N" on the outcome journal detail. The real action interceptor
// reports into the context-scoped collector; here the fake Invoke stands in for it
// by recording an unverified governed action through the same context channel.
func TestExecuteRecordsUnverifiedActionsInOutcomeDetail(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{
		{text: "taking an action", toolCalls: []mind.ToolUseBlock{{ID: "call_1", Name: "world_edit", Input: `{}`}}},
		{text: "closing", toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"Did a governed action."}`)}},
	}}
	runner, ws := testRunner(t, provider)

	req := chatRequest("Take a governed action", "go")
	req.EpisodeID = "evt-unverified-1"
	req.Invoke = func(ctx context.Context, _ int, _ mind.ToolUseBlock) (string, bool) {
		// Stand in for the action interceptor: a governed action that did not earn
		// objective trust on this run (compensable/irreversible, or a failed reversible).
		tool.ActionCollectorFromContext(ctx).Record(false)
		return "action taken", false // not a tool error → tool_failures stays 0
	}

	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	journal, jerr := ws.ListJournal(context.Background(), "", 10)
	if jerr != nil {
		t.Fatalf("ListJournal: %v", jerr)
	}
	var detail string
	for _, e := range journal {
		if e.ID == "journal_outcome_evt-unverified-1" && e.Kind == "outcome" {
			detail = e.Detail
		}
	}
	if detail != "unverified_actions=1" {
		t.Fatalf("outcome detail = %q, want unverified_actions=1", detail)
	}
}

// TestExecuteAllVerifiedActionsHasEmptyDetail verifies that an episode whose
// governed actions were ALL verified records empty detail (governed - verified = 0):
// taking governed actions is not itself a distill disqualifier — only unverified
// ones are.
func TestExecuteAllVerifiedActionsHasEmptyDetail(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{
		{text: "taking an action", toolCalls: []mind.ToolUseBlock{{ID: "call_1", Name: "world_edit", Input: `{}`}}},
		{text: "closing", toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"Did a verified action."}`)}},
	}}
	runner, ws := testRunner(t, provider)

	req := chatRequest("Take a verified action", "go")
	req.EpisodeID = "evt-verified-1"
	req.Invoke = func(ctx context.Context, _ int, _ mind.ToolUseBlock) (string, bool) {
		tool.ActionCollectorFromContext(ctx).Record(true) // verified governed action
		return "action taken", false
	}

	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	journal, jerr := ws.ListJournal(context.Background(), "", 10)
	if jerr != nil {
		t.Fatalf("ListJournal: %v", jerr)
	}
	found := false
	for _, e := range journal {
		if e.ID == "journal_outcome_evt-verified-1" && e.Kind == "outcome" {
			found = true
			if e.Detail != "" {
				t.Fatalf("all-verified episode detail = %q, want empty", e.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("verified-action episode left no outcome journal: %#v", journal)
	}
}

// TestExecuteCleanEpisodeHasEmptyDetail verifies a fully clean episode (no tool
// failures, not salvaged) records empty detail — backward-compatible with readers
// that treat empty detail as "clean".
func TestExecuteCleanEpisodeHasEmptyDetail(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{{
		text:      "answer",
		toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"All good."}`)},
	}}}
	runner, ws := testRunner(t, provider)

	req := chatRequest("Handle", "hi")
	req.EpisodeID = "evt-clean-1"
	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	journal, jerr := ws.ListJournal(context.Background(), "", 10)
	if jerr != nil {
		t.Fatalf("ListJournal: %v", jerr)
	}
	found := false
	for _, e := range journal {
		if e.ID == "journal_outcome_evt-clean-1" && e.Kind == "outcome" {
			found = true
			if e.Detail != "" {
				t.Fatalf("clean episode detail = %q, want empty", e.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("clean episode left no outcome journal: %#v", journal)
	}
}

// TestExecuteExposesEpisodeIDToDispatchedTools verifies the write side of §4.3
// parent linkage at its real handoff point: episode.Execute installs its id in the
// ctx it passes to req.Invoke, so a tool it dispatches (in production, the
// agent-spawn tool) reads the running episode's id via agent.EpisodeIDFromCtx. This
// covers the Execute→Invoke link that the higher-level Spawn tests stub past.
func TestExecuteExposesEpisodeIDToDispatchedTools(t *testing.T) {
	var seen string
	provider := &episodeTestProvider{streams: []providerResponse{
		{text: "use a tool", toolCalls: []mind.ToolUseBlock{{ID: "c1", Name: "probe", Input: `{}`}}},
		{text: "closing", toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"Probed."}`)}},
	}}
	runner, _ := testRunner(t, provider)

	req := chatRequest("Probe", "go")
	req.EpisodeID = "ep_probe_1"
	req.Invoke = func(ctx context.Context, _ int, _ mind.ToolUseBlock) (string, bool) {
		seen = agent.EpisodeIDFromCtx(ctx)
		return "ok", false
	}
	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if seen != "ep_probe_1" {
		t.Fatalf("dispatched tool saw episode id %q, want ep_probe_1", seen)
	}
}

// TestExecuteRecordsParentEpisodeID verifies §4.3 parent linkage: an episode
// whose request carries a ParentEpisodeID stamps it on the outcome journal so the
// parent→child episode tree is recoverable.
func TestExecuteRecordsParentEpisodeID(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{{
		text:      "child work",
		toolCalls: []mind.ToolUseBlock{closeCall(`{"status":"done","summary":"Child episode done."}`)},
	}}}
	runner, ws := testRunner(t, provider)

	req := chatRequest("Child goal", "go")
	req.EpisodeID = "ep_child_1"
	req.ParentEpisodeID = "ep_parent_1"
	if _, err := runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	parent, err := ws.OutcomeParentEpisodeID(context.Background(), "ep_child_1")
	if err != nil {
		t.Fatalf("OutcomeParentEpisodeID: %v", err)
	}
	if parent != "ep_parent_1" {
		t.Fatalf("parent episode id = %q, want ep_parent_1", parent)
	}
}

// TestExecuteFailedEpisodeRecordsParentEpisodeID verifies the parent link is
// recorded even when the episode fails mid-run (failEpisode path), so a failed
// child episode is still attributable to its parent.
func TestExecuteFailedEpisodeRecordsParentEpisodeID(t *testing.T) {
	provider := &episodeTestProvider{streams: []providerResponse{{err: errors.New("stream boom")}}}
	runner, ws := testRunner(t, provider)

	req := chatRequest("", "hi")
	req.EpisodeID = "ep_child_fail"
	req.ParentEpisodeID = "ep_parent_fail"
	if _, err := runner.Execute(context.Background(), req); err == nil {
		t.Fatal("Execute() error = nil, want stream error")
	}
	parent, err := ws.OutcomeParentEpisodeID(context.Background(), "ep_child_fail")
	if err != nil {
		t.Fatalf("OutcomeParentEpisodeID: %v", err)
	}
	if parent != "ep_parent_fail" {
		t.Fatalf("parent on failed episode = %q, want ep_parent_fail", parent)
	}
}

func TestParseOutcomeRejectsBlankSummary(t *testing.T) {
	for _, summary := range []string{"", " ", "\t\n"} {
		raw := `{"status":"done","summary":"` + summary + `"}`
		if _, err := parseOutcome(raw); err == nil {
			t.Fatalf("parseOutcome accepted blank summary %q", summary)
		}
	}
	// A real summary still parses.
	if _, err := parseOutcome(`{"status":"done","summary":"did the thing"}`); err != nil {
		t.Fatalf("parseOutcome rejected a valid outcome: %v", err)
	}
}

func TestParseOutcomeValueCreatedUSD(t *testing.T) {
	out, err := parseOutcome(`{"status":"done","summary":"did the thing","value_created_usd":8.0}`)
	if err != nil {
		t.Fatalf("parseOutcome rejected value_created_usd: %v", err)
	}
	if out.ValueCreatedUSD != 8.0 {
		t.Fatalf("ValueCreatedUSD = %v, want 8.0", out.ValueCreatedUSD)
	}
	if _, err := parseOutcome(`{"status":"done","summary":"did the thing","value_created_usd":-1}`); err == nil {
		t.Fatal("parseOutcome accepted negative value_created_usd")
	}
}

func TestInferStatus(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{"plain_answer", "Here is your answer.", "done"},
		{"need_is_not_blocked", "You need to run make build first.", "done"},
		{"awaiting_is_not_waiting", "The file you were awaiting is ready.", "done"},
		{"needed_substring", "All needed changes are applied.", "done"},
		{"empty", "", "blocked"},
		{"blocked_word", "I am blocked waiting for credentials.", "blocked"},
		{"stuck", "I'm stuck on the failing test.", "blocked"},
		{"unable", "Unable to access the repository.", "blocked"},
		{"handed_off", "Handed off to the ops team.", "handed_off"},
		{"handoff", "handoff complete.", "handed_off"},
		{"handing_off", "Handing off now.", "handed_off"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := inferStatus(tc.text); got != tc.want {
				t.Fatalf("inferStatus(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func TestComposeSystemContent(t *testing.T) {
	db := openEpisodeWorldTestDB(t)
	ws := world.NewStore(db.DB)
	ctx := context.Background()
	if err := ws.CreateCommitment(ctx, world.Commitment{
		ID:    "commit_episode_prompt",
		Kind:  "project",
		Title: "Ship episode kernel",
		State: "active",
	}); err != nil {
		t.Fatalf("CreateCommitment() error = %v", err)
	}
	if _, _, err := ws.Remember(ctx, world.MemoryRecord{
		ID: "memory_concise", Kind: world.MemoryProfile, Scope: world.MemoryScopeGlobal,
		Content: "User prefers concise answers.",
	}); err != nil {
		t.Fatalf("Remember() error = %v", err)
	}
	id := &world.Identity{Dir: t.TempDir()}
	if err := os.WriteFile(filepath.Join(id.Dir, "digest.md"), []byte("name: Test Daimon\n"), 0o644); err != nil {
		t.Fatalf("write digest: %v", err)
	}

	system := composeSystem(ctx, agent.CognitiveRequest{
		Goal:    "Handle the chat",
		Trigger: "answer concisely for the user",
		Persona: "You are friendly.",
		Rules:   "Never reveal secrets.",
	}, ws, id, nil)

	for _, want := range []string{
		"name: Test Daimon",
		"project/Ship episode kernel/active/no due",
		"You are friendly.",
		"Never reveal secrets.",
		"User prefers concise answers.",
		"Handle the chat",
		"episode_close",
	} {
		if !strings.Contains(system, want) {
			t.Fatalf("system prompt missing %q:\n%s", want, system)
		}
	}
}

// TestComposeSystemFusesCanonicalMemoryAndJournal verifies the single World
// retrieval facade spans its typed aggregates without a second fusion layer.
func TestComposeSystemFusesCanonicalMemoryAndJournal(t *testing.T) {
	db := openEpisodeWorldTestDB(t)
	ws := world.NewStore(db.DB)
	ctx := context.Background()
	if err := ws.AppendJournal(ctx, world.JournalEntry{
		ID: "j_storage", Kind: "decision", Summary: "chose SQLite for local storage", Detail: "WAL mode preserves durable local writes",
	}); err != nil {
		t.Fatalf("AppendJournal: %v", err)
	}
	if _, _, err := ws.Remember(ctx, world.MemoryRecord{
		ID: "memory_storage_backup", Kind: world.MemoryProcedural, Scope: world.MemoryScopeGlobal,
		Content: "Back up SQLite before changing the storage schema.",
	}); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	system := composeSystem(ctx, agent.CognitiveRequest{
		Goal:    "Respond to the user's message",
		Trigger: "what SQLite storage mode and schema backup process did we choose",
	}, ws, &world.Identity{Dir: t.TempDir()}, nil)

	if !strings.Contains(system, "chose SQLite for local storage") {
		t.Fatalf("expected world journal hit in memories section:\n%s", system)
	}
	if !strings.Contains(system, "WAL mode preserves durable local writes") {
		t.Fatalf("expected world journal detail in memories section:\n%s", system)
	}
	if !strings.Contains(system, "Back up SQLite before changing the storage schema") {
		t.Fatalf("expected canonical procedural memory in the same context pack:\n%s", system)
	}
	if !strings.Contains(system, "[world/journal/decision id=j_storage sensitivity=public trust=unknown state=current rev=0]") {
		t.Fatalf("expected kind label in memories section:\n%s", system)
	}
}

// stubDigester is a fixed value digester for the composer test.
type stubDigester struct{ digest string }

func (s stubDigester) Digest() string { return s.digest }

// TestComposeSystemInjectsValues verifies the high-confidence values digest is
// rendered as its own section when a digester is wired, and omitted otherwise.
func TestComposeSystemInjectsValues(t *testing.T) {
	db := openEpisodeWorldTestDB(t)
	ws := world.NewStore(db.DB)
	ctx := context.Background()
	id := &world.Identity{Dir: t.TempDir()}
	req := agent.CognitiveRequest{Goal: "do a thing"}

	withValues := composeSystem(ctx, req, ws, id, stubDigester{digest: "- [travel] no red-eye flights (confidence 0.90)"})
	if !strings.Contains(withValues, "## Values") || !strings.Contains(withValues, "no red-eye flights") {
		t.Fatalf("values section missing:\n%s", withValues)
	}

	without := composeSystem(ctx, req, ws, id, stubDigester{digest: "   "})
	if strings.Contains(without, "## Values") {
		t.Fatalf("empty digest should omit the values section:\n%s", without)
	}

	nilCase := composeSystem(ctx, req, ws, id, nil)
	if strings.Contains(nilCase, "## Values") {
		t.Fatalf("nil digester should omit the values section:\n%s", nilCase)
	}
}
