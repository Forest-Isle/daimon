package dpo

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/replay"
)

// ex builds a tool-calling provider exchange sharing a fixed system prompt and
// messages so tests can control whether two exchanges land in the same prompt
// group. It carries a tool call so labelSession will consider it for an outcome.
func ex(sessionID string, iter int, sys, msgs, resp string) agent.ProviderExchange {
	e := ex0(sessionID, iter, sys, msgs, resp)
	e.ToolCallsJSON = json.RawMessage(`[{"id":"c","name":"t","input":"{}"}]`)
	return e
}

// ex0 builds a provider exchange with no tool calls (a pure text turn or the
// empty precursor of a streaming tool_use fallback).
func ex0(sessionID string, iter int, sys, msgs, resp string) agent.ProviderExchange {
	return agent.ProviderExchange{
		SessionID:    sessionID,
		Iteration:    iter,
		Model:        "m",
		SystemPrompt: sys,
		MessagesJSON: json.RawMessage(msgs),
		ResponseText: resp,
	}
}

func TestOutcomePairsSuccessBeatsFailure(t *testing.T) {
	sys, msgs := "you are an agent", `[{"role":"user","content":"do X"}]`
	sessions := []replay.Session{
		{
			SessionID: "win",
			Exchanges: []agent.ProviderExchange{ex("win", 0, sys, msgs, "good answer")},
			Tools:     []agent.ToolRoundTrip{{SessionID: "win", Iteration: 0, ToolName: "t", Succeeded: true}},
		},
		{
			SessionID: "lose",
			Exchanges: []agent.ProviderExchange{ex("lose", 0, sys, msgs, "bad answer")},
			Tools:     []agent.ToolRoundTrip{{SessionID: "lose", Iteration: 0, ToolName: "t", Succeeded: false}},
		},
	}

	pairs := OutcomePairs(sessions)
	if len(pairs) != 1 {
		t.Fatalf("want 1 pair, got %d", len(pairs))
	}
	p := pairs[0]
	if !strings.Contains(p.Chosen, "good answer") {
		t.Errorf("chosen should come from succeeded exchange, got %q", p.Chosen)
	}
	if !strings.Contains(p.Rejected, "bad answer") {
		t.Errorf("rejected should come from failed exchange, got %q", p.Rejected)
	}
	if p.Source != SourceOutcome {
		t.Errorf("source = %q, want %q", p.Source, SourceOutcome)
	}
	if p.Meta["chosen_session"] != "win" || p.Meta["rejected_session"] != "lose" {
		t.Errorf("unexpected provenance meta: %+v", p.Meta)
	}
}

func TestOutcomePairsAllSameOutcomeYieldsNone(t *testing.T) {
	sys, msgs := "sys", `[{"role":"user","content":"q"}]`
	mkSession := func(id string, ok bool) replay.Session {
		return replay.Session{
			SessionID: id,
			Exchanges: []agent.ProviderExchange{ex(id, 0, sys, msgs, "resp-"+id)},
			Tools:     []agent.ToolRoundTrip{{SessionID: id, Iteration: 0, Succeeded: ok}},
		}
	}

	allWin := []replay.Session{mkSession("a", true), mkSession("b", true)}
	if got := OutcomePairs(allWin); len(got) != 0 {
		t.Errorf("all-success group should yield 0 pairs, got %d", len(got))
	}

	allLose := []replay.Session{mkSession("a", false), mkSession("b", false)}
	if got := OutcomePairs(allLose); len(got) != 0 {
		t.Errorf("all-failure group should yield 0 pairs, got %d", len(got))
	}
}

func TestOutcomePairsExcludePrivateOrSecretReplaySessionsByDefault(t *testing.T) {
	sys, msgs := "sys", `[{"role":"user","content":"q"}]`
	sessions := []replay.Session{
		{
			SessionID: "win", Exchanges: []agent.ProviderExchange{ex("win", 0, sys, msgs, "good")},
			Tools: []agent.ToolRoundTrip{{SessionID: "win", Iteration: 0, Succeeded: true}},
		},
		{
			SessionID: "private-loss", TrainingExcluded: true,
			Exchanges: []agent.ProviderExchange{ex("private-loss", 0, sys, msgs, "private bad")},
			Tools:     []agent.ToolRoundTrip{{SessionID: "private-loss", Iteration: 0, Succeeded: false}},
		},
	}
	if pairs := OutcomePairs(sessions); len(pairs) != 0 {
		t.Fatalf("training-excluded replay produced %d DPO pair(s)", len(pairs))
	}
}

func TestOutcomePairsSkipsExchangesWithoutToolOutcome(t *testing.T) {
	sys, msgs := "sys", `[{"role":"user","content":"q"}]`
	sessions := []replay.Session{
		{
			SessionID: "text-only",
			Exchanges: []agent.ProviderExchange{ex("text-only", 0, sys, msgs, "prose")},
			// no Tools: iteration 0 has no outcome label.
		},
	}
	if got := OutcomePairs(sessions); len(got) != 0 {
		t.Errorf("text-only exchange should not pair, got %d", len(got))
	}
}

func TestPromptKeyStability(t *testing.T) {
	sys, msgs := "same", `[{"role":"user","content":"same"}]`
	a := ex("s1", 0, sys, msgs, "r1")
	b := ex("s2", 3, sys, msgs, "r2")
	if PromptKey(a) != PromptKey(b) {
		t.Errorf("same system+messages must share a prompt key")
	}

	c := ex("s3", 0, "different", msgs, "r3")
	if PromptKey(a) == PromptKey(c) {
		t.Errorf("different system prompt must change the key")
	}
}

func TestPromptKeyCoversFullContract(t *testing.T) {
	sys, msgs := "sys", `[{"role":"user","content":"q"}]`
	base := ex("s", 0, sys, msgs, "r")
	base.ToolsJSON = nil
	base.ToolChoice = ""
	base.ThinkingBudget = 0
	baseKey := PromptKey(base)

	tools := base
	tools.ToolsJSON = []byte(`[{"name":"bash"}]`)
	if PromptKey(tools) == baseKey {
		t.Error("differing tool affordances must change the key")
	}

	choice := base
	choice.ToolChoice = "required"
	if PromptKey(choice) == baseKey {
		t.Error("differing tool choice must change the key")
	}

	think := base
	think.ThinkingBudget = 1024
	if PromptKey(think) == baseKey {
		t.Error("differing thinking budget must change the key")
	}
}

func TestPromptKeyNoFieldBoundaryCollision(t *testing.T) {
	// Length-prefixing must stop one field's tail from merging into the next:
	// system="ab",choice="" and system="a",choice="b" would collide under naive
	// concatenation.
	a := agent.ProviderExchange{SystemPrompt: "ab", ToolChoice: ""}
	b := agent.ProviderExchange{SystemPrompt: "a", ToolChoice: "b"}
	if PromptKey(a) == PromptKey(b) {
		t.Error("field boundaries must be unambiguous")
	}
}

func TestLabelSessionSeparatesEpisodesByIterationReset(t *testing.T) {
	sys, msgs := "sys", `[{"role":"user","content":"q"}]`
	// One session, two episodes: episode 1 runs iterations 0,1; episode 2
	// restarts at iteration 0. A session-wide iteration map would fold the two
	// iteration-0 tool outcomes (success in ep1, failure in ep2) and mislabel
	// ep1's exchange as failed.
	s := replay.Session{
		SessionID: "multi",
		Exchanges: []agent.ProviderExchange{
			ex("multi", 0, sys, msgs, "ep1-iter0"),
			ex("multi", 1, sys, msgs, "ep1-iter1"),
			ex("multi", 0, sys, msgs, "ep2-iter0"),
		},
		Tools: []agent.ToolRoundTrip{
			{SessionID: "multi", Iteration: 0, Succeeded: true},  // ep1 iter0
			{SessionID: "multi", Iteration: 1, Succeeded: true},  // ep1 iter1
			{SessionID: "multi", Iteration: 0, Succeeded: false}, // ep2 iter0
		},
	}

	labeled := labelSession(s)
	if len(labeled) != 3 {
		t.Fatalf("want 3 labeled exchanges, got %d", len(labeled))
	}
	want := []bool{true, true, false}
	for i, le := range labeled {
		if le.succeeded != want[i] {
			t.Errorf("exchange %d (%q): succeeded=%v, want %v", i, le.ex.ResponseText, le.succeeded, want[i])
		}
	}
}

func TestLabelSessionSkipsFallbackPrecursor(t *testing.T) {
	sys, msgs := "sys", `[{"role":"user","content":"q"}]`
	// A streaming tool_use fallback records an empty-tool-call precursor and then
	// the real tool-calling exchange, both at the same iteration. The single tool
	// round-trip belongs to the real exchange; the precursor must not steal it.
	s := replay.Session{
		SessionID: "fb",
		Exchanges: []agent.ProviderExchange{
			ex0("fb", 0, sys, msgs, "precursor"),
			ex("fb", 0, sys, msgs, "real"),
		},
		Tools: []agent.ToolRoundTrip{{SessionID: "fb", Iteration: 0, Succeeded: true}},
	}

	labeled := labelSession(s)
	if len(labeled) != 1 {
		t.Fatalf("want 1 labeled exchange, got %d", len(labeled))
	}
	if labeled[0].ex.ResponseText != "real" {
		t.Errorf("labeled the wrong exchange: got %q, want %q", labeled[0].ex.ResponseText, "real")
	}
	if !labeled[0].succeeded {
		t.Errorf("real exchange should inherit the succeeded outcome")
	}
}

func TestLabelSessionUndecodableCallsProtectCursor(t *testing.T) {
	sys, msgs := "sys", `[{"role":"user","content":"q"}]`
	// The first exchange has a non-empty but undecodable tool-calls payload and
	// owns the recorded outcome. A second, decodable exchange at the same
	// iteration must not steal that outcome.
	bad := ex0("s", 0, sys, msgs, "bad")
	bad.ToolCallsJSON = json.RawMessage(`{"not":"an array"`)
	s := replay.Session{
		SessionID: "s",
		Exchanges: []agent.ProviderExchange{
			bad,
			ex("s", 0, sys, msgs, "later"),
		},
		Tools: []agent.ToolRoundTrip{{SessionID: "s", Iteration: 0, Succeeded: true}},
	}

	labeled := labelSession(s)
	for _, le := range labeled {
		if le.ex.ResponseText == "later" {
			t.Fatalf("later exchange stole the undecodable exchange's outcome")
		}
	}
	if len(labeled) != 0 {
		t.Fatalf("undecodable owner should not emit and its outcome is consumed; got %d labeled", len(labeled))
	}
}

func TestLabelSessionFoldsMultipleToolsPerIteration(t *testing.T) {
	sys, msgs := "sys", `[{"role":"user","content":"q"}]`
	s := replay.Session{
		SessionID: "s",
		Exchanges: []agent.ProviderExchange{ex("s", 0, sys, msgs, "r")},
		Tools: []agent.ToolRoundTrip{
			{SessionID: "s", Iteration: 0, Succeeded: true},
			{SessionID: "s", Iteration: 0, Succeeded: false}, // any failure taints the iteration
		},
	}
	labeled := labelSession(s)
	if len(labeled) != 1 || labeled[0].succeeded {
		t.Fatalf("iteration with a failed tool must label failed, got %+v", labeled)
	}
}

func TestRenderResponseDistinguishesToolInputs(t *testing.T) {
	base := agent.ProviderExchange{SessionID: "s", ResponseText: "act"}
	a := base
	a.ToolCallsJSON = json.RawMessage(`[{"id":"1","name":"bash","input":"ls"}]`)
	b := base
	b.ToolCallsJSON = json.RawMessage(`[{"id":"2","name":"bash","input":"rm -rf /"}]`)

	if RenderResponse(a) == RenderResponse(b) {
		t.Fatal("same tool with different input must not render identically")
	}
	if !strings.Contains(RenderResponse(a), "ls") {
		t.Errorf("tool input not rendered: %q", RenderResponse(a))
	}
}

func TestWriteJSONLSchema(t *testing.T) {
	pairs := []Pair{{
		Prompt:   "p",
		Chosen:   "c",
		Rejected: "r",
		Source:   SourceOutcome,
		Meta:     map[string]string{"prompt_key": "k"},
	}}

	var buf bytes.Buffer
	n, err := WriteJSONL(&buf, pairs)
	if err != nil {
		t.Fatalf("WriteJSONL: %v", err)
	}
	if n != 1 {
		t.Fatalf("want 1 record written, got %d", n)
	}

	var rec map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &rec); err != nil {
		t.Fatalf("output line is not valid JSON: %v", err)
	}
	for _, field := range []string{"prompt", "chosen", "rejected"} {
		if _, ok := rec[field]; !ok {
			t.Errorf("missing required trl field %q", field)
		}
	}
}
