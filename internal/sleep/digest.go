package sleep

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/Forest-Isle/daimon/internal/world"
)

// digestMemoryID is the stable global id. Owner-specific digests append a
// deterministic partition suffix so maintenance never combines user scopes.
const digestMemoryID = "fact_sleep_digest"

const digestJournalLimit = 30

const digestSystemPrompt = `You are the consolidation phase of a personal agent. Given the agent's active commitments, recent append-only journal, and active long-term memories, write a concise self-digest (5-10 sentences) capturing: what the agent is currently responsible for, the through-lines in recent activity, and anything that looks unresolved or worth surfacing. Write in plain prose, second person ("You are ..."). Do not invent facts not present in the input.`

// DigestJob regenerates one canonical self-digest per exact owner partition.
// Each stable record is updated in place and remains isolated at recall time.
type DigestJob struct {
	world      *world.Store
	summarizer Summarizer
}

// NewDigestJob builds the digest job over a world store and an LLM summarizer.
func NewDigestJob(w *world.Store, s Summarizer) *DigestJob {
	return &DigestJob{world: w, summarizer: s}
}

func (j *DigestJob) Name() string { return "digest" }

func (j *DigestJob) Run(ctx context.Context) (string, error) {
	if j.world == nil || j.summarizer == nil {
		return "", fmt.Errorf("digest: world store and summarizer are required")
	}

	partitions, err := j.world.ListMemoryPartitions(ctx)
	if err != nil {
		return "", fmt.Errorf("digest: list owner partitions: %w", err)
	}
	if changed := MaintenancePartitions(ctx); len(changed) > 0 {
		partitions = intersectDigestPartitions(partitions, changed)
	}
	if len(partitions) == 0 {
		return "nothing to digest (empty world)", nil
	}
	written, attempted := 0, 0
	for _, partition := range partitions {
		commitments, sensitivity, err := j.world.CommitmentsDigestPartition(ctx, partition, "")
		if err != nil {
			return "", fmt.Errorf("digest: read commitment partition %q: %w", partition.Key(), err)
		}
		entries, err := j.world.ListJournalPartition(ctx, partition, digestJournalLimit)
		if err != nil {
			return "", fmt.Errorf("digest: read journal partition: %w", err)
		}
		memories, err := j.world.ListMemoriesPartition(ctx, partition, digestJournalLimit)
		if err != nil {
			return "", fmt.Errorf("digest: read memory partition: %w", err)
		}
		for _, entry := range entries {
			sensitivity = stricterDigestSensitivity(sensitivity, entry.Sensitivity)
		}
		for _, record := range memories {
			sensitivity = stricterDigestSensitivity(sensitivity, record.Sensitivity)
		}
		content, empty := buildDigestInput(commitments, entries, memories)
		if empty {
			continue
		}
		attempted++
		digest, err := j.summarizer.Complete(ctx, digestSystemPrompt, content)
		if err != nil {
			return "", fmt.Errorf("digest: summarize partition %q: %w", partition.Key(), err)
		}
		digest = strings.TrimSpace(digest)
		if digest == "" {
			continue
		}
		if err := j.world.PutSystemMemory(ctx, world.MemoryRecord{
			ID: digestID(partition), Kind: world.MemoryAutobiographical, Scope: partition.Scope,
			UserID: partition.UserID, SessionID: partition.SessionID,
			Title: "Consolidated self-digest", Content: digest, Importance: 8,
			Confidence: 1, Source: "sleep_digest", Sensitivity: sensitivity,
		}); err != nil {
			return "", fmt.Errorf("digest: persist memory partition %q: %w", partition.Key(), err)
		}
		written++
	}
	if written == 0 {
		if attempted == 0 {
			return "nothing new to digest", nil
		}
		return "summarizer returned empty digest", nil
	}
	return fmt.Sprintf("regenerated %d self-digest(s)", written), nil
}

func stricterDigestSensitivity(a, b world.MemorySensitivity) world.MemorySensitivity {
	rank := func(value world.MemorySensitivity) int {
		switch value {
		case world.MemorySecret:
			return 3
		case world.MemoryPrivate:
			return 2
		default:
			return 1
		}
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

func intersectDigestPartitions(available, changed []world.MemoryPartition) []world.MemoryPartition {
	availableByKey := make(map[string]world.MemoryPartition, len(available))
	for _, partition := range available {
		availableByKey[partition.Key()] = partition
	}
	result := make([]world.MemoryPartition, 0, len(changed))
	for _, partition := range changed {
		if current, ok := availableByKey[partition.Key()]; ok {
			result = append(result, current)
		}
	}
	return result
}

func digestID(partition world.MemoryPartition) string {
	if partition.Scope == world.MemoryScopeGlobal && partition.UserID == "" && partition.SessionID == "" {
		return digestMemoryID
	}
	sum := sha256.Sum256([]byte(partition.Key()))
	return digestMemoryID + "_" + hex.EncodeToString(sum[:8])
}

// buildDigestInput renders the world state the digest is computed from and
// reports empty=true when there is nothing worth summarizing (no commitments and
// no usable journal entries) so the job can skip a pointless LLM call. The
// "(none)" placeholders keep the prompt well-formed when only one section is empty.
func buildDigestInput(commitments string, entries []world.JournalEntry, memories []world.MemoryRecord) (string, bool) {
	hasCommitments := false
	if c := strings.TrimSpace(commitments); c != "" && !strings.EqualFold(c, "None.") {
		hasCommitments = true
	}

	var b strings.Builder
	b.WriteString("## Active commitments\n")
	if hasCommitments {
		b.WriteString(strings.TrimSpace(commitments) + "\n")
	} else {
		b.WriteString("(none)\n")
	}
	b.WriteString("\n## Recent journal\n")
	hasJournal := false
	for _, e := range entries {
		if e.ID == digestMemoryID {
			continue // never feed the prior digest back into itself
		}
		summary := strings.TrimSpace(e.Summary)
		if summary == "" {
			continue
		}
		kind := e.Kind
		if kind == "" {
			kind = "entry"
		}
		fmt.Fprintf(&b, "- [%s] %s\n", kind, summary)
		hasJournal = true
	}
	if !hasJournal {
		b.WriteString("(none)\n")
	}
	b.WriteString("\n## Active long-term memories\n")
	hasMemories := false
	for _, memory := range memories {
		if memory.Source == "sleep_digest" {
			continue
		}
		content := strings.TrimSpace(memory.Title)
		if detail := strings.TrimSpace(memory.Content); detail != "" && !strings.EqualFold(content, detail) {
			content = strings.TrimSpace(content + " — " + detail)
		}
		if content == "" {
			continue
		}
		fmt.Fprintf(&b, "- [%s] %s\n", memory.Kind, content)
		hasMemories = true
	}
	if !hasMemories {
		b.WriteString("(none)\n")
	}
	return b.String(), !hasCommitments && !hasJournal && !hasMemories
}
