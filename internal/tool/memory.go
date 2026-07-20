package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/Forest-Isle/daimon/internal/world"
	"github.com/google/uuid"
)

// MemoryTool is the sole LLM-facing long-term memory tool. All writes target
// the canonical World store and are staged into the active Episode transaction.
type MemoryTool struct {
	store *world.Store
}

type MemoryInput struct {
	Operation   string `json:"operation"`
	Content     string `json:"content"`
	Title       string `json:"title"`
	Category    string `json:"category"`
	Kind        string `json:"kind"`
	MemoryID    string `json:"memory_id"`
	Limit       int    `json:"limit"`
	Scope       string `json:"scope"`
	Sensitivity string `json:"sensitivity"`
	Importance  int    `json:"importance"`
}

func NewMemoryTool(store *world.Store) *MemoryTool { return &MemoryTool{store: store} }

func (t *MemoryTool) Name() string { return "memory" }
func (t *MemoryTool) Description() string {
	return "Manage canonical long-term memory. Writes commit atomically with the episode outcome; delete is a recoverable soft-forget."
}
func (t *MemoryTool) RequiresApproval() bool { return true }
func (t *MemoryTool) Capabilities() ToolCapabilities {
	return ToolCapabilities{
		IsDestructive:  true,
		ApprovalMode:   "auto",
		ParallelSafety: ParallelNever,
		Reversibility:  "irreversible",
	}
}

func (t *MemoryTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"operation": map[string]any{"type": "string", "enum": []string{"save", "search", "delete", "list"}},
			"content":   map[string]any{"type": "string", "description": "Fact to save or query text to search."},
			"title":     map[string]any{"type": "string", "description": "Optional concise title for save."},
			"category":  map[string]any{"type": "string", "description": "Optional domain category stored as metadata."},
			"kind": map[string]any{
				"type": "string", "enum": []string{"semantic", "episodic", "procedural", "profile", "autobiographical"},
			},
			"memory_id": map[string]any{"type": "string", "description": "Required for delete."},
			"limit":     map[string]any{"type": "integer", "description": "Maximum search/list results."},
			"scope": map[string]any{
				"type": "string", "enum": []string{"session", "user", "global"},
			},
			"sensitivity": map[string]any{
				"type": "string", "enum": []string{"public", "private", "secret"},
			},
			"importance": map[string]any{"type": "integer", "minimum": 1, "maximum": 10},
		},
		"required": []string{"operation"},
	}
}

func (t *MemoryTool) Execute(ctx context.Context, input []byte) (Result, error) {
	if t == nil || t.store == nil {
		return Result{Error: "memory: world store unavailable"}, nil
	}
	var in MemoryInput
	if err := json.Unmarshal(input, &in); err != nil {
		return Result{Error: "memory: invalid input: " + err.Error()}, nil
	}
	switch strings.ToLower(strings.TrimSpace(in.Operation)) {
	case "save":
		return t.save(ctx, in)
	case "search":
		return t.search(ctx, in)
	case "delete":
		return t.delete(ctx, in)
	case "list":
		return t.list(ctx, in)
	default:
		return Result{Error: fmt.Sprintf("memory: unknown operation %q", in.Operation)}, nil
	}
}

func (t *MemoryTool) save(ctx context.Context, in MemoryInput) (Result, error) {
	content := strings.TrimSpace(in.Content)
	if content == "" {
		return Result{Error: "memory save: content is required"}, nil
	}
	owner := world.MemoryOwnerFromContext(ctx)
	record := world.MemoryRecord{
		ID: "memory_" + uuid.NewString(), Kind: world.MemoryKind(strings.TrimSpace(in.Kind)),
		Scope: world.MemoryScope(strings.TrimSpace(in.Scope)), UserID: owner.UserID, SessionID: owner.SessionID,
		Title: strings.TrimSpace(in.Title), Content: content,
		Sensitivity: world.MemorySensitivity(strings.TrimSpace(in.Sensitivity)),
		Importance:  in.Importance, Source: "memory_tool", ActorType: world.ActorModel,
	}
	if record.Kind == "" {
		record.Kind = kindForMemoryCategory(in.Category)
	}
	if record.Scope == "" {
		if owner.UserID != "" {
			record.Scope = world.MemoryScopeUser
		} else {
			record.Scope = world.MemoryScopeGlobal
		}
	}
	if in.Category != "" {
		record.Metadata = map[string]string{"category": strings.ToLower(strings.TrimSpace(in.Category))}
	}
	var err error
	record, err = world.NormalizeMemoryRecord(record)
	if err != nil {
		return Result{Error: "memory save: " + err.Error()}, nil
	}
	if buffer := WorldMutationBufferFromContext(ctx); buffer != nil {
		projection := stagedMemories(ctx)
		existingID := ""
		if id, ok := exactStagedMemoryID(projection, record); ok {
			if !memoryPolicyStrengthens(projection.records[id], record) {
				return Result{Output: "memory already staged: " + id}, nil
			}
			record.ID = id
			existingID = id
		} else {
			if id, found, findErr := t.store.FindExactActiveMemoryID(ctx, record); findErr != nil {
				return Result{Error: "memory save: " + findErr.Error()}, nil
			} else if found && !projection.forgotten[id] {
				record.ID = id
				existingID = id
			}
		}
		body, marshalErr := json.Marshal(record)
		if marshalErr != nil {
			return Result{Error: "memory save: " + marshalErr.Error()}, nil
		}
		buffer.Stage(world.Mutation{Op: "memory.remember", Body: body})
		if existingID != "" {
			return Result{Output: "memory policy merge staged: " + existingID + " (commits with episode outcome)"}, nil
		}
		return Result{Output: "memory staged: " + record.ID + " (commits with episode outcome)"}, nil
	}
	id, created, err := t.store.Remember(ctx, record)
	if err != nil {
		return Result{Error: "memory save: " + err.Error()}, nil
	}
	if !created {
		return Result{Output: "memory already exists: " + id}, nil
	}
	return Result{Output: "memory saved: " + id}, nil
}

func (t *MemoryTool) search(ctx context.Context, in MemoryInput) (Result, error) {
	query := strings.TrimSpace(in.Content)
	if query == "" {
		return Result{Error: "memory search: content is required"}, nil
	}
	owner := world.MemoryOwnerFromContext(ctx)
	kinds := memoryKindNames()
	if strings.TrimSpace(in.Kind) != "" {
		kinds = []string{strings.TrimSpace(in.Kind)}
	}
	hits, err := t.store.Retrieve(ctx, world.Query{
		Text: query, Kinds: kinds, Limit: normalizedMemoryLimit(in.Limit, 10),
		UserID: owner.UserID, SessionID: owner.SessionID,
	})
	if err != nil && len(hits) == 0 {
		return Result{Error: "memory search: " + err.Error()}, nil
	}
	hits = projectStagedMemoryHits(ctx, hits, query, kinds, owner, normalizedMemoryLimit(in.Limit, 10))
	if len(hits) == 0 {
		return Result{Output: "No matching memories found."}, nil
	}
	var b strings.Builder
	for i, hit := range hits {
		content := strings.TrimSpace(hit.Title)
		if detail := strings.TrimSpace(hit.Text); detail != "" && !strings.EqualFold(content, detail) {
			if content != "" {
				content += " — "
			}
			content += detail
		}
		fmt.Fprintf(&b, "%d. %s [%s/%s] %s\n", i+1, hit.ID, hit.Source, hit.Kind, truncateMemoryRunes(content, 240))
	}
	return Result{Output: strings.TrimRight(b.String(), "\n")}, nil
}

func (t *MemoryTool) delete(ctx context.Context, in MemoryInput) (Result, error) {
	id := strings.TrimSpace(in.MemoryID)
	if id == "" {
		return Result{Error: "memory delete: memory_id is required"}, nil
	}
	owner := world.MemoryOwnerFromContext(ctx)
	if buffer := WorldMutationBufferFromContext(ctx); buffer != nil {
		projection := stagedMemories(ctx)
		if projection.forgotten[id] {
			return Result{Error: "memory delete: memory not active in current owner scope"}, nil
		}
		if record, ok := projection.records[id]; ok {
			if record.Status != world.MemoryActive || !memoryVisible(record, owner) {
				return Result{Error: "memory delete: memory not active in current owner scope"}, nil
			}
			buffer.Stage(world.Mutation{Op: "memory.forget", Target: id})
			return Result{Output: "memory forget staged: " + id + " (commits with episode outcome)"}, nil
		}
	}
	record, err := t.store.GetMemory(ctx, id)
	if err != nil {
		return Result{Error: "memory delete: " + err.Error()}, nil
	}
	if record.Status != world.MemoryActive || !memoryVisible(record, owner) {
		return Result{Error: "memory delete: memory not active in current owner scope"}, nil
	}
	if buffer := WorldMutationBufferFromContext(ctx); buffer != nil {
		buffer.Stage(world.Mutation{Op: "memory.forget", Target: id})
		return Result{Output: "memory forget staged: " + id + " (commits with episode outcome)"}, nil
	}
	if err := t.store.ForgetMemory(ctx, id); err != nil {
		return Result{Error: "memory delete: " + err.Error()}, nil
	}
	return Result{Output: "memory forgotten: " + id}, nil
}

func (t *MemoryTool) list(ctx context.Context, in MemoryInput) (Result, error) {
	owner := world.MemoryOwnerFromContext(ctx)
	query := world.MemoryQuery{
		UserID: owner.UserID, SessionID: owner.SessionID,
		Limit: normalizedMemoryLimit(in.Limit, 20),
	}
	if in.Scope != "" {
		query.Scopes = []world.MemoryScope{world.MemoryScope(strings.TrimSpace(in.Scope))}
	}
	if in.Kind != "" {
		query.Kinds = []world.MemoryKind{world.MemoryKind(strings.TrimSpace(in.Kind))}
	}
	records, err := t.store.ListMemories(ctx, query)
	if err != nil {
		return Result{Error: "memory list: " + err.Error()}, nil
	}
	records = projectStagedMemoryList(ctx, records, query, owner)
	if len(records) == 0 {
		return Result{Output: "No memories found."}, nil
	}
	var b strings.Builder
	for i, record := range records {
		content := record.Title
		if content == "" {
			content = record.Content
		}
		fmt.Fprintf(&b, "%d. %s [%s/%s] %s\n", i+1, record.ID, record.Scope, record.Kind, truncateMemoryRunes(content, 180))
	}
	return Result{Output: strings.TrimRight(b.String(), "\n")}, nil
}

type stagedMemoryProjection struct {
	records   map[string]world.MemoryRecord
	forgotten map[string]bool
}

func exactStagedMemoryID(projection stagedMemoryProjection, candidate world.MemoryRecord) (string, bool) {
	matched := ""
	for id, record := range projection.records {
		if projection.forgotten[id] || record.Status != world.MemoryActive {
			continue
		}
		if record.Kind == candidate.Kind && record.Scope == candidate.Scope &&
			record.UserID == candidate.UserID && record.SessionID == candidate.SessionID &&
			record.Title == candidate.Title && record.Content == candidate.Content &&
			(matched == "" || id < matched) {
			matched = id
		}
	}
	return matched, matched != ""
}

func stagedMemories(ctx context.Context) stagedMemoryProjection {
	projection := stagedMemoryProjection{
		records: make(map[string]world.MemoryRecord), forgotten: make(map[string]bool),
	}
	buffer := WorldMutationBufferFromContext(ctx)
	if buffer == nil {
		return projection
	}
	for _, mutation := range buffer.Snapshot() {
		switch mutation.Op {
		case "memory.remember":
			var record world.MemoryRecord
			if json.Unmarshal(mutation.Body, &record) == nil && record.ID != "" {
				if current, ok := projection.records[record.ID]; ok {
					record = mergeStagedMemoryPolicy(current, record)
				}
				projection.records[record.ID] = record
				delete(projection.forgotten, record.ID)
			}
		case "memory.supersede":
			projection.forgotten[strings.TrimSpace(mutation.Target)] = true
			var record world.MemoryRecord
			if json.Unmarshal(mutation.Body, &record) == nil && record.ID != "" {
				projection.records[record.ID] = record
			}
		case "memory.forget":
			id := strings.TrimSpace(mutation.Target)
			projection.forgotten[id] = true
			delete(projection.records, id)
		}
	}
	return projection
}

func mergeStagedMemoryPolicy(current, candidate world.MemoryRecord) world.MemoryRecord {
	if memorySensitivityRank(current.Sensitivity) > memorySensitivityRank(candidate.Sensitivity) {
		candidate.Sensitivity = current.Sensitivity
	}
	candidate.Importance = max(current.Importance, candidate.Importance)
	if current.Confidence > candidate.Confidence {
		candidate.Confidence = current.Confidence
	}
	if len(current.Metadata) > 0 {
		merged := make(map[string]string, len(current.Metadata)+len(candidate.Metadata))
		for key, value := range current.Metadata {
			merged[key] = value
		}
		for key, value := range candidate.Metadata {
			merged[key] = value
		}
		candidate.Metadata = merged
	}
	return candidate
}

func memoryPolicyStrengthens(current, candidate world.MemoryRecord) bool {
	return memorySensitivityRank(candidate.Sensitivity) > memorySensitivityRank(current.Sensitivity) ||
		candidate.Importance > current.Importance || candidate.Confidence > current.Confidence
}

func memorySensitivityRank(value world.MemorySensitivity) int {
	switch value {
	case world.MemorySecret:
		return 3
	case world.MemoryPrivate:
		return 2
	default:
		return 1
	}
}

func projectStagedMemoryHits(ctx context.Context, base []world.Hit, query string, kinds []string, owner world.MemoryOwner, limit int) []world.Hit {
	projection := stagedMemories(ctx)
	result := make([]world.Hit, 0, len(base)+len(projection.records))
	seen := make(map[string]bool)
	allowedKinds := make(map[string]bool, len(kinds))
	for _, kind := range kinds {
		allowedKinds[strings.ToLower(strings.TrimSpace(kind))] = true
	}
	for _, hit := range base {
		if projection.forgotten[hit.ID] {
			continue
		}
		if record, staged := projection.records[hit.ID]; staged {
			if !memoryVisible(record, owner) || record.Sensitivity == world.MemorySecret ||
				!allowedMemoryKind(allowedKinds, record.Kind) || !stagedMemoryMatches(query, record.Title+" "+record.Content) {
				continue
			}
			hit.Kind = string(record.Kind)
			hit.Title, hit.Text = record.Title, record.Content
			hit.Scope, hit.UserID, hit.SessionID = string(record.Scope), record.UserID, record.SessionID
			hit.Importance, hit.Confidence = record.Importance, record.Confidence
		}
		result = append(result, hit)
		seen[hit.ID] = true
	}
	for _, record := range projection.records {
		if seen[record.ID] || !memoryVisible(record, owner) || record.Sensitivity == world.MemorySecret ||
			!allowedMemoryKind(allowedKinds, record.Kind) || !stagedMemoryMatches(query, record.Title+" "+record.Content) {
			continue
		}
		result = append(result, world.Hit{
			Source: "memory", ID: record.ID, Kind: string(record.Kind),
			Title: record.Title, Text: record.Content, Scope: string(record.Scope),
			UserID: record.UserID, SessionID: record.SessionID,
			Importance: record.Importance, Confidence: record.Confidence, Score: 1,
		})
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].Score != result[j].Score {
			return result[i].Score > result[j].Score
		}
		return result[i].ID < result[j].ID
	})
	if len(result) > limit {
		result = result[:limit]
	}
	return result
}

func projectStagedMemoryList(ctx context.Context, base []world.MemoryRecord, query world.MemoryQuery, owner world.MemoryOwner) []world.MemoryRecord {
	projection := stagedMemories(ctx)
	result := make([]world.MemoryRecord, 0, len(base)+len(projection.records))
	seen := make(map[string]bool)
	for _, record := range base {
		if projection.forgotten[record.ID] {
			continue
		}
		if staged, ok := projection.records[record.ID]; ok {
			record = staged
			if !memoryVisible(record, owner) || record.Sensitivity == world.MemorySecret ||
				!memoryRecordMatchesQuery(record, query) {
				continue
			}
		}
		result = append(result, record)
		seen[record.ID] = true
	}
	for _, record := range projection.records {
		if seen[record.ID] || !memoryVisible(record, owner) || record.Sensitivity == world.MemorySecret ||
			!memoryRecordMatchesQuery(record, query) {
			continue
		}
		result = append(result, record)
	}
	sort.SliceStable(result, func(i, j int) bool {
		_, stagedI := projection.records[result[i].ID]
		_, stagedJ := projection.records[result[j].ID]
		if stagedI != stagedJ {
			return stagedI
		}
		if result[i].UpdatedAt != result[j].UpdatedAt {
			return result[i].UpdatedAt > result[j].UpdatedAt
		}
		return result[i].ID < result[j].ID
	})
	if len(result) > query.Limit {
		result = result[:query.Limit]
	}
	return result
}

func allowedMemoryKind(allowed map[string]bool, kind world.MemoryKind) bool {
	return len(allowed) == 0 || allowed[string(kind)]
}

func memoryRecordMatchesQuery(record world.MemoryRecord, query world.MemoryQuery) bool {
	if len(query.Kinds) > 0 {
		match := false
		for _, kind := range query.Kinds {
			match = match || record.Kind == kind
		}
		if !match {
			return false
		}
	}
	if len(query.Scopes) > 0 {
		match := false
		for _, scope := range query.Scopes {
			match = match || record.Scope == scope
		}
		if !match {
			return false
		}
	}
	return true
}

func memoryVisible(record world.MemoryRecord, owner world.MemoryOwner) bool {
	switch record.Scope {
	case world.MemoryScopeGlobal:
		return true
	case world.MemoryScopeUser:
		return record.UserID == "" || record.UserID == owner.UserID
	case world.MemoryScopeSession:
		return owner.SessionID != "" && record.SessionID == owner.SessionID &&
			(record.UserID == "" || record.UserID == owner.UserID)
	default:
		return false
	}
}

func stagedMemoryMatches(query, content string) bool {
	content = strings.ToLower(content)
	for _, term := range strings.Fields(strings.ToLower(query)) {
		if strings.Contains(content, term) {
			return true
		}
	}
	return strings.Contains(content, strings.ToLower(strings.TrimSpace(query)))
}

func memoryKindNames() []string {
	return []string{"semantic", "episodic", "procedural", "profile", "autobiographical"}
}

func kindForMemoryCategory(category string) world.MemoryKind {
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "preference", "identity", "profile":
		return world.MemoryProfile
	case "decision", "autobiographical":
		return world.MemoryAutobiographical
	case "procedure", "strategy", "procedural":
		return world.MemoryProcedural
	case "episode", "episodic":
		return world.MemoryEpisodic
	default:
		return world.MemorySemantic
	}
}

func normalizedMemoryLimit(value, fallback int) int {
	if value <= 0 {
		return fallback
	}
	if value > 100 {
		return 100
	}
	return value
}

func truncateMemoryRunes(value string, limit int) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit-1]) + "…"
}
