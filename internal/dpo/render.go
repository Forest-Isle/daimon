// Package dpo turns recorded agent replay trajectories into Direct Preference
// Optimization (DPO) training data. It is the offline export side of the agent
// trajectory preference-alignment pipeline: it reads reconstructed replay
// sessions and pairs their provider exchanges into (prompt, chosen, rejected)
// triples suitable for a trl DPOTrainer.
//
// This package never contacts a provider and never re-runs anything — it only
// renders and pairs what was already recorded.
package dpo

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/mind"
)

// RenderPrompt renders an exchange's input context (system prompt + messages)
// into a human-readable prompt string for the DPO prompt field. Grouping does
// not depend on this rendering — PromptKey hashes the raw recorded bytes — so
// this stays purely presentational.
func RenderPrompt(ex agent.ProviderExchange) string {
	var b strings.Builder
	b.WriteString("## System\n")
	b.WriteString(ex.SystemPrompt)
	b.WriteString("\n\n## Messages\n")
	b.WriteString(renderMessages(ex.MessagesJSON))
	return b.String()
}

// renderMessages renders a recorded MessagesJSON array (a marshalled
// []mind.CompletionMessage) as one line per turn. On any decode failure it
// degrades to the raw JSON rather than dropping context.
func renderMessages(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "(none)"
	}
	var msgs []mind.CompletionMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return "(raw) " + string(raw)
	}
	lines := make([]string, 0, len(msgs))
	for _, m := range msgs {
		lines = append(lines, renderMessage(m))
	}
	return strings.Join(lines, "\n")
}

// renderMessage renders one conversation turn including its extended-thinking,
// tool-call and tool-result fields, so distinct contexts remain visibly
// distinct. The extended-thinking Signature is intentionally omitted: it is an
// opaque API verification token, not context the model reasons over, so it adds
// no training signal. Grouping is unaffected — PromptKey hashes the raw recorded
// bytes, which retain the signature.
func renderMessage(m mind.CompletionMessage) string {
	role := m.Role
	if role == "" {
		role = "?"
	}
	var b strings.Builder
	b.WriteString(role)
	b.WriteString(": ")
	b.WriteString(m.Content)
	if m.Thinking != "" {
		b.WriteString(fmt.Sprintf(" [thinking %s]", m.Thinking))
	}
	if m.ToolName != "" || m.ToolInput != "" || m.ToolUseID != "" {
		b.WriteString(fmt.Sprintf(" [tool_result id=%s name=%s input=%s]", m.ToolUseID, m.ToolName, m.ToolInput))
	}
	for _, tb := range m.ToolBlocks {
		b.WriteString(fmt.Sprintf(" [tool_use id=%s %s(%s)]", tb.ID, tb.Name, tb.Input))
	}
	return b.String()
}

// RenderResponse renders an exchange's model output (prose + tool calls) into
// the canonical response string used as a DPO chosen/rejected side. Tool-call
// inputs are included verbatim, so two responses that call the same tool with
// different arguments do not collapse to an identical string.
func RenderResponse(ex agent.ProviderExchange) string {
	parts := make([]string, 0, 2)
	if ex.ResponseText != "" {
		parts = append(parts, ex.ResponseText)
	}
	if calls := renderToolCalls(ex.ToolCallsJSON); calls != "" {
		parts = append(parts, "## Tool calls\n"+calls)
	}
	return strings.Join(parts, "\n\n")
}

// renderToolCalls renders a recorded ToolCallsJSON array (a marshalled
// []mind.ToolUseBlock) as one line per call: name(input). An empty payload
// yields an empty string; an undecodable one degrades to raw JSON.
func renderToolCalls(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var calls []mind.ToolUseBlock
	if err := json.Unmarshal(raw, &calls); err != nil {
		return "(raw) " + string(raw)
	}
	lines := make([]string, 0, len(calls))
	for _, c := range calls {
		name := c.Name
		if name == "" {
			name = "?"
		}
		lines = append(lines, fmt.Sprintf("%s(%s)", name, c.Input))
	}
	return strings.Join(lines, "\n")
}

// PromptKey returns the SHA-256 hex of an exchange's raw recorded input
// (system prompt + messages bytes). Hashing the recorded bytes — not the
// human-rendered prompt — keeps grouping faithful to the true input identity:
// exchanges group together only when their recorded context is byte-identical,
// so distinct tool contexts never collide.
func PromptKey(ex agent.ProviderExchange) string {
	h := sha256.New()
	h.Write([]byte(ex.SystemPrompt))
	h.Write([]byte{0})
	h.Write(ex.MessagesJSON)
	return hex.EncodeToString(h.Sum(nil))
}
