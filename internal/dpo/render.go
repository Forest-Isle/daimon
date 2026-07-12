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
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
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

// PromptKey returns the SHA-256 hex of an exchange's complete recorded model
// input: the system prompt, messages, tool affordances, and decoding contract
// (tool choice and thinking budget). Hashing the recorded bytes — not the
// human-rendered prompt — keeps grouping faithful to the true input identity, so
// two exchanges group together only when the model saw the same context under
// the same contract. Each field is length-prefixed so no concatenation of one
// field's tail with the next field can forge a colliding key.
func PromptKey(ex agent.ProviderExchange) string {
	h := sha256.New()
	hashField(h, []byte(ex.SystemPrompt))
	hashField(h, ex.MessagesJSON)
	hashField(h, ex.ToolsJSON)
	hashField(h, []byte(ex.ToolChoice))
	hashField(h, []byte(fmt.Sprintf("%d", ex.ThinkingBudget)))
	return hex.EncodeToString(h.Sum(nil))
}

// hashField writes one length-prefixed field into h so the boundary between
// fields is unambiguous regardless of their contents.
func hashField(h hash.Hash, data []byte) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(data)))
	h.Write(lenBuf[:])
	h.Write(data)
}
