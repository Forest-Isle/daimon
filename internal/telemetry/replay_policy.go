package telemetry

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/Forest-Isle/daimon/internal/agent"
)

type DataClassification string

const (
	ClassificationPublic  DataClassification = "public"
	ClassificationPrivate DataClassification = "private"
	ClassificationSecret  DataClassification = "secret"
)

var (
	credentialAssignment = regexp.MustCompile(`(?i)["']?(password|passwd|api[_ -]?key|access[_ -]?token|auth[_ -]?token|client[_ -]?secret)["']?\s*(?:is|=|:)\s*["']?[^"'\s,}]+`)
	bearerCredential     = regexp.MustCompile(`(?i)bearer\s+[a-z0-9._~+/=-]{8,}`)
	providerCredential   = regexp.MustCompile(`\b(?:sk|xox[baprs]|gh[pousr])[-_][A-Za-z0-9_-]{8,}\b`)
	secretSensitivity    = regexp.MustCompile(`(?i)["']?sensitivity["']?\s*[:=]\s*["']?secret["']?`)
	privateSensitivity   = regexp.MustCompile(`(?i)["']?sensitivity["']?\s*[:=]\s*["']?private["']?`)
	emailAddress         = regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b`)
	userHomePath         = regexp.MustCompile(`(?:/Users/|/home/)[^/\s"']+`)
)

// ClassifyReplayEvent conservatively classifies recorded payloads before they
// reach disk or a training export. Secret events retain operational metadata
// only; private events remain local but are not training eligible.
func ClassifyReplayEvent(event agent.Event) DataClassification {
	if event == nil {
		return ClassificationPublic
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return ClassificationPrivate
	}
	text := string(raw)
	if credentialAssignment.MatchString(text) || bearerCredential.MatchString(text) ||
		providerCredential.MatchString(text) || secretSensitivity.MatchString(text) ||
		strings.Contains(text, "-----BEGIN PRIVATE KEY-----") {
		return ClassificationSecret
	}
	if privateSensitivity.MatchString(text) || emailAddress.MatchString(text) || userHomePath.MatchString(text) {
		return ClassificationPrivate
	}
	return ClassificationPublic
}

func redactSecretReplayEvent(event agent.Event) agent.Event {
	switch value := event.(type) {
	case agent.ProviderExchange:
		value.SystemPrompt = "[REDACTED: secret replay payload]"
		value.MessagesJSON = json.RawMessage(`[]`)
		value.ResponseText = "[REDACTED]"
		value.ToolCallsJSON = json.RawMessage(`[]`)
		value.ToolsJSON = nil
		value.ToolChoice = ""
		return value
	case agent.ToolRoundTrip:
		value.ArgsJSON = json.RawMessage(`{}`)
		value.ResultJSON = json.RawMessage(`{}`)
		return value
	case agent.TurnClosed:
		value.FinalReply = "[REDACTED]"
		return value
	default:
		return event
	}
}
