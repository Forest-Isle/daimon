package telemetry

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Forest-Isle/daimon/internal/agent"
)

type ReplayRecord struct {
	TS               string             `json:"ts"`
	Type             string             `json:"type"`
	Classification   DataClassification `json:"classification,omitempty"`
	Redacted         bool               `json:"redacted,omitempty"`
	TrainingEligible *bool              `json:"training_eligible,omitempty"`
	Payload          json.RawMessage    `json:"payload"`
}

type ReplayRecorder struct {
	mu          sync.Mutex
	dir         string
	file        *os.File
	currentDate string
	now         func() time.Time
	sessions    map[string]DataClassification
}

func NewReplayRecorder(dir string) (*ReplayRecorder, error) {
	if dir == "" {
		return nil, fmt.Errorf("replay dir is required")
	}
	return &ReplayRecorder{
		dir: dir, now: time.Now, sessions: make(map[string]DataClassification),
	}, nil
}

func (r *ReplayRecorder) Subscribe(bus agent.EventBus) agent.Subscription {
	if r == nil || bus == nil {
		return nil
	}
	return bus.Subscribe(func(event agent.Event) {
		_ = r.Record(event)
	})
}

func (r *ReplayRecorder) Record(event agent.Event) error {
	if r == nil || event == nil || !isReplayEvent(event) {
		return nil
	}
	classification := ClassifyReplayEvent(event)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions == nil {
		r.sessions = make(map[string]DataClassification)
	}
	if sessionID := replayEventSessionID(event); sessionID != "" {
		classification = stricterReplayClassification(classification, r.sessions[sessionID])
		r.sessions[sessionID] = classification
	}
	redacted := classification == ClassificationSecret
	if redacted {
		event = redactSecretReplayEvent(event)
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal replay payload: %w", err)
	}

	now := r.currentTime().UTC()
	trainingEligible := classification == ClassificationPublic
	record := ReplayRecord{
		TS: now.Format(time.RFC3339Nano), Type: event.EventType(),
		Classification: classification, Redacted: redacted,
		TrainingEligible: &trainingEligible, Payload: payload,
	}
	line, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal replay record: %w", err)
	}

	if err := r.openForDateLocked(now.Format("2006-01-02")); err != nil {
		return err
	}
	if _, err := r.file.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("write replay event: %w", err)
	}
	return nil
}

func replayEventSessionID(event agent.Event) string {
	switch value := event.(type) {
	case agent.ProviderExchange:
		return value.SessionID
	case agent.ToolRoundTrip:
		return value.SessionID
	case agent.TurnClosed:
		return value.SessionID
	case agent.EpisodeSalvaged:
		return value.SessionID
	default:
		return ""
	}
}

func stricterReplayClassification(a, b DataClassification) DataClassification {
	rank := func(value DataClassification) int {
		switch value {
		case ClassificationSecret:
			return 3
		case ClassificationPrivate:
			return 2
		case ClassificationPublic:
			return 1
		default:
			return 0
		}
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

func (r *ReplayRecorder) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil {
		return nil
	}
	err := r.file.Close()
	r.file = nil
	return err
}

func (r *ReplayRecorder) currentTime() time.Time {
	if r.now == nil {
		return time.Now()
	}
	return r.now()
}

func (r *ReplayRecorder) openForDateLocked(date string) error {
	if r.file != nil && r.currentDate == date {
		return nil
	}
	if r.file != nil {
		if err := r.file.Close(); err != nil {
			return fmt.Errorf("close replay file: %w", err)
		}
		r.file = nil
	}
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return fmt.Errorf("create replay dir: %w", err)
	}
	path := filepath.Join(r.dir, date+".jsonl")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open replay file: %w", err)
	}
	r.file = file
	r.currentDate = date
	return nil
}

func isReplayEvent(event agent.Event) bool {
	switch event.(type) {
	case agent.ProviderExchange, agent.ToolRoundTrip, agent.TurnClosed, agent.EpisodeSalvaged:
		return true
	default:
		return false
	}
}
