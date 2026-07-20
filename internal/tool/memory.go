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
	Operation        string `json:"operation"`
	Content          string `json:"content"`
	Title            string `json:"title"`
	Category         string `json:"category"`
	Kind             string `json:"kind"`
	MemoryID         string `json:"memory_id"`
	RelatedMemoryID  string `json:"related_memory_id"`
	RelationHint     string `json:"relation_hint"`
	ExpectedRevision int    `json:"expected_revision"`
	Reason           string `json:"reason"`
	TraceID          string `json:"trace_id"`
	Feedback         string `json:"feedback"`
	Limit            int    `json:"limit"`
	Scope            string `json:"scope"`
	Sensitivity      string `json:"sensitivity"`
	Importance       int    `json:"importance"`
}

func NewMemoryTool(store *world.Store) *MemoryTool { return &MemoryTool{store: store} }

func (t *MemoryTool) Name() string { return "memory" }
func (t *MemoryTool) Description() string {
	return "Search and govern canonical long-term memory. Save, supersede, restore, and soft-forget writes commit atomically with the episode outcome and support revision checks."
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
			"operation": map[string]any{"type": "string", "enum": []string{"save", "supersede", "restore", "search", "feedback", "delete", "hard_purge", "list", "storage_report"}},
			"content":   map[string]any{"type": "string", "description": "Fact to save or query text to search."},
			"title":     map[string]any{"type": "string", "description": "Optional concise title for save."},
			"category":  map[string]any{"type": "string", "description": "Optional domain category stored as metadata."},
			"kind": map[string]any{
				"type": "string", "enum": []string{"semantic", "episodic", "procedural", "profile", "autobiographical"},
			},
			"memory_id": map[string]any{"type": "string", "description": "Target for supersede, restore, or delete."},
			"related_memory_id": map[string]any{
				"type": "string", "description": "Optional active memory related to a save; use with relation_hint and expected_revision.",
			},
			"relation_hint": map[string]any{
				"type": "string", "enum": []string{"duplicate", "supersedes", "contradicts", "supports", "coexists", "uncertain"},
			},
			"expected_revision": map[string]any{
				"type": "integer", "minimum": 1, "description": "Optimistic concurrency revision observed by the caller.",
			},
			"reason":   map[string]any{"type": "string", "description": "Human-readable reason recorded in the audit trail."},
			"trace_id": map[string]any{"type": "string", "description": "Recall trace returned by search; required for feedback."},
			"feedback": map[string]any{
				"type": "string", "enum": []string{"helpful", "irrelevant", "stale", "wrong", "missing"},
			},
			"limit": map[string]any{"type": "integer", "description": "Maximum search/list results."},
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
	owner := world.MemoryOwnerFromContext(ctx)
	ctx = world.WithDataAccess(ctx, world.DataAccess{
		Principal: owner, Use: world.UseToolSearch,
	})
	write := world.MemoryWriteContextFromContext(ctx)
	if write.Actor == world.ActorUnknown {
		write.Actor = world.ActorModel
		write.EvidenceType = world.EvidenceModelInference
		ctx = world.WithMemoryWriteContext(ctx, write)
	}
	var in MemoryInput
	if err := json.Unmarshal(input, &in); err != nil {
		return Result{Error: "memory: invalid input: " + err.Error()}, nil
	}
	switch strings.ToLower(strings.TrimSpace(in.Operation)) {
	case "save":
		return t.save(ctx, in)
	case "supersede":
		return t.supersede(ctx, in)
	case "restore":
		return t.restore(ctx, in)
	case "search":
		return t.search(ctx, in)
	case "feedback":
		return t.feedback(ctx, in)
	case "delete":
		return t.delete(ctx, in)
	case "hard_purge":
		return t.purge(ctx, in)
	case "list":
		return t.list(ctx, in)
	case "storage_report":
		return t.storageReport(ctx)
	default:
		return Result{Error: fmt.Sprintf("memory: unknown operation %q", in.Operation)}, nil
	}
}

func (t *MemoryTool) save(ctx context.Context, in MemoryInput) (Result, error) {
	content := strings.TrimSpace(in.Content)
	if content == "" {
		return Result{Error: "memory save: content is required"}, nil
	}
	relatedID := strings.TrimSpace(in.RelatedMemoryID)
	relation, err := normalizedMemoryRelationHint(in.RelationHint)
	if err != nil {
		return Result{Error: "memory save: " + err.Error()}, nil
	}
	if relatedID == "" && relation != "" {
		return Result{Error: "memory save: relation_hint requires related_memory_id"}, nil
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
	// Authenticated model writes are always owned by that principal. Match the
	// World command's owner stamping before duplicate lookup so a requested
	// global scope cannot probe or collide with another canonical owner.
	if owner.UserID != "" {
		if record.Scope == world.MemoryScopeSession && owner.SessionID != "" {
			record.UserID, record.SessionID = owner.UserID, owner.SessionID
		} else {
			record.Scope = world.MemoryScopeUser
			record.UserID, record.SessionID = owner.UserID, ""
		}
	}
	if in.Category != "" {
		record.Metadata = map[string]string{"category": strings.ToLower(strings.TrimSpace(in.Category))}
	}
	relatedRevision := in.ExpectedRevision
	if relatedID != "" {
		related, relatedErr := t.memoryForMutation(ctx, relatedID)
		if relatedErr != nil {
			return Result{Error: "memory save: " + relatedErr.Error()}, nil
		}
		if related.Status != world.MemoryActive {
			return Result{Error: "memory save: related memory is not active"}, nil
		}
		if relatedRevision == 0 {
			relatedRevision = related.Revision
		}
		if related.Revision != relatedRevision {
			return Result{Error: fmt.Sprintf("memory save: memory %q changed since revision %d", relatedID, relatedRevision)}, nil
		}
		record.Scope, record.UserID, record.SessionID = related.Scope, related.UserID, related.SessionID
		if relation == "" {
			relation = world.RelationSupersedes
		}
		if relation == world.RelationSupersedes {
			record.SupersedesID = relatedID
		}
	}
	record, err = world.NormalizeMemoryRecord(record)
	if err != nil {
		return Result{Error: "memory save: " + err.Error()}, nil
	}
	if buffer := WorldMutationBufferFromContext(ctx); buffer != nil {
		if relatedID != "" {
			body, marshalErr := json.Marshal(record)
			if marshalErr != nil {
				return Result{Error: "memory save: " + marshalErr.Error()}, nil
			}
			buffer.Stage(world.Mutation{
				Op: "memory.remember", Target: relatedID, Body: body,
				ExpectedRevision: relatedRevision, RelationHint: relation, Reason: strings.TrimSpace(in.Reason),
			})
			return Result{Output: "related memory staged: " + record.ID + " (commits with episode outcome)"}, nil
		}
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
	write := world.MemoryWriteContextFromContext(ctx)
	write.RelatedMemoryID = relatedID
	write.RelationHint = relation
	write.ExpectedRevision = relatedRevision
	write.Reason = strings.TrimSpace(in.Reason)
	result, err := t.store.SubmitMemory(world.WithMemoryWriteContext(ctx, write), record)
	if err != nil {
		return Result{Error: "memory save: " + err.Error()}, nil
	}
	if result.CandidateID != "" {
		return Result{Output: "memory confirmation requested: " + result.CandidateID}, nil
	}
	if !result.Created {
		return Result{Output: "memory already exists: " + result.MemoryID}, nil
	}
	return Result{Output: "memory saved: " + result.MemoryID}, nil
}

func (t *MemoryTool) supersede(ctx context.Context, in MemoryInput) (Result, error) {
	id := strings.TrimSpace(in.MemoryID)
	content := strings.TrimSpace(in.Content)
	if id == "" || content == "" {
		return Result{Error: "memory supersede: memory_id and content are required"}, nil
	}
	old, err := t.memoryForMutation(ctx, id)
	if err != nil {
		return Result{Error: "memory supersede: " + err.Error()}, nil
	}
	if old.Status != world.MemoryActive {
		return Result{Error: "memory supersede: target memory is not active"}, nil
	}
	expectedRevision := in.ExpectedRevision
	if expectedRevision == 0 {
		expectedRevision = old.Revision
	}
	if old.Revision != expectedRevision {
		return Result{Error: fmt.Sprintf("memory supersede: memory %q changed since revision %d", id, expectedRevision)}, nil
	}
	replacement := world.MemoryRecord{
		ID: "memory_" + uuid.NewString(), Kind: old.Kind, Scope: old.Scope,
		UserID: old.UserID, SessionID: old.SessionID, Title: strings.TrimSpace(in.Title),
		Content: content, Sensitivity: old.Sensitivity, Importance: in.Importance,
		Source: "memory_tool", ActorType: world.ActorModel, SupersedesID: id,
	}
	if in.Kind != "" {
		replacement.Kind = world.MemoryKind(strings.TrimSpace(in.Kind))
	}
	if in.Scope != "" && world.MemoryScope(strings.TrimSpace(in.Scope)) != old.Scope {
		return Result{Error: "memory supersede: replacement must keep the target owner scope"}, nil
	}
	if in.Sensitivity != "" {
		requested := world.MemorySensitivity(strings.TrimSpace(in.Sensitivity))
		if memorySensitivityRank(requested) < memorySensitivityRank(old.Sensitivity) {
			return Result{Error: "memory supersede: replacement cannot lower target sensitivity"}, nil
		}
		replacement.Sensitivity = requested
	}
	if in.Category != "" {
		replacement.Metadata = map[string]string{"category": strings.ToLower(strings.TrimSpace(in.Category))}
	}
	replacement, err = world.NormalizeMemoryRecord(replacement)
	if err != nil {
		return Result{Error: "memory supersede: " + err.Error()}, nil
	}
	if buffer := WorldMutationBufferFromContext(ctx); buffer != nil {
		body, marshalErr := json.Marshal(replacement)
		if marshalErr != nil {
			return Result{Error: "memory supersede: " + marshalErr.Error()}, nil
		}
		buffer.Stage(world.Mutation{
			Op: "memory.supersede", Target: id, Body: body,
			ExpectedRevision: expectedRevision, RelationHint: world.RelationSupersedes,
			Reason: strings.TrimSpace(in.Reason),
		})
		return Result{Output: "memory supersede staged: " + replacement.ID + " (commits with episode outcome)"}, nil
	}
	write := world.MemoryWriteContextFromContext(ctx)
	write.RelatedMemoryID, write.RelationHint = id, world.RelationSupersedes
	write.ExpectedRevision, write.Reason = expectedRevision, strings.TrimSpace(in.Reason)
	newID, _, err := t.store.SupersedeMemoryCAS(world.WithMemoryWriteContext(ctx, write), id, expectedRevision, replacement)
	if err != nil {
		return Result{Error: "memory supersede: " + err.Error()}, nil
	}
	return Result{Output: "memory superseded: " + id + " -> " + newID}, nil
}

func (t *MemoryTool) restore(ctx context.Context, in MemoryInput) (Result, error) {
	id := strings.TrimSpace(in.MemoryID)
	if id == "" || in.ExpectedRevision <= 0 {
		return Result{Error: "memory restore: memory_id and expected_revision are required"}, nil
	}
	record, err := t.memoryForMutation(ctx, id)
	if err != nil {
		return Result{Error: "memory restore: " + err.Error()}, nil
	}
	if record.Status != world.MemoryForgotten {
		return Result{Error: "memory restore: target memory is not forgotten"}, nil
	}
	if record.Revision != in.ExpectedRevision {
		return Result{Error: fmt.Sprintf("memory restore: memory %q changed since revision %d", id, in.ExpectedRevision)}, nil
	}
	if buffer := WorldMutationBufferFromContext(ctx); buffer != nil {
		projected := record
		projected.Status, projected.StorageTier = world.MemoryActive, world.StorageHot
		projected.ValidTo, projected.Revision = "", record.Revision+1
		body, marshalErr := json.Marshal(projected)
		if marshalErr != nil {
			return Result{Error: "memory restore: " + marshalErr.Error()}, nil
		}
		buffer.Stage(world.Mutation{
			Op: "memory.restore", Target: id, Body: body,
			ExpectedRevision: in.ExpectedRevision, Reason: strings.TrimSpace(in.Reason),
		})
		return Result{Output: "memory restore staged: " + id + " (commits with episode outcome)"}, nil
	}
	write := world.MemoryWriteContextFromContext(ctx)
	write.ExpectedRevision, write.Reason = in.ExpectedRevision, strings.TrimSpace(in.Reason)
	if err := t.store.RestoreMemory(world.WithMemoryWriteContext(ctx, write), id, in.ExpectedRevision); err != nil {
		return Result{Error: "memory restore: " + err.Error()}, nil
	}
	return Result{Output: "memory restored: " + id}, nil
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
	hits, trace, err := t.store.RetrieveWithTrace(ctx, world.Query{
		Text: query, Kinds: kinds, Limit: normalizedMemoryLimit(in.Limit, 10),
		UserID: owner.UserID, SessionID: owner.SessionID,
	})
	if err != nil && len(hits) == 0 {
		return Result{Error: "memory search: " + err.Error()}, nil
	}
	hits = projectStagedMemoryHits(ctx, hits, query, kinds, owner, normalizedMemoryLimit(in.Limit, 10))
	if len(hits) == 0 {
		return Result{Output: fmt.Sprintf("Recall trace: %s\nNo matching memories found.", trace.TraceID)}, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Recall trace: %s\n", trace.TraceID)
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

func (t *MemoryTool) feedback(ctx context.Context, in MemoryInput) (Result, error) {
	detail := strings.TrimSpace(in.Reason)
	if detail == "" {
		detail = strings.TrimSpace(in.Content)
	}
	id, err := t.store.RecordMemoryFeedback(ctx, world.MemoryFeedback{
		TraceID: strings.TrimSpace(in.TraceID), MemoryID: strings.TrimSpace(in.MemoryID),
		Feedback: strings.TrimSpace(in.Feedback), Detail: detail,
	})
	if err != nil {
		return Result{Error: "memory feedback: " + err.Error()}, nil
	}
	return Result{Output: "memory feedback recorded: " + id}, nil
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
			if record.Status != world.MemoryActive || !memoryWritable(record, owner) {
				return Result{Error: "memory delete: memory not active in current owner scope"}, nil
			}
			expectedRevision := in.ExpectedRevision
			if expectedRevision == 0 {
				expectedRevision = record.Revision
			}
			if record.Revision != expectedRevision {
				return Result{Error: fmt.Sprintf("memory delete: memory %q changed since revision %d", id, expectedRevision)}, nil
			}
			buffer.Stage(world.Mutation{
				Op: "memory.forget", Target: id, ExpectedRevision: expectedRevision,
				Reason: strings.TrimSpace(in.Reason),
			})
			return Result{Output: "memory forget staged: " + id + " (commits with episode outcome)"}, nil
		}
	}
	record, err := t.store.GetMemory(ctx, id)
	if err != nil {
		return Result{Error: "memory delete: " + err.Error()}, nil
	}
	if record.Status != world.MemoryActive || !memoryWritable(record, owner) {
		return Result{Error: "memory delete: memory not active in current owner scope"}, nil
	}
	expectedRevision := in.ExpectedRevision
	if expectedRevision == 0 {
		expectedRevision = record.Revision
	}
	if record.Revision != expectedRevision {
		return Result{Error: fmt.Sprintf("memory delete: memory %q changed since revision %d", id, expectedRevision)}, nil
	}
	if buffer := WorldMutationBufferFromContext(ctx); buffer != nil {
		buffer.Stage(world.Mutation{
			Op: "memory.forget", Target: id, ExpectedRevision: expectedRevision,
			Reason: strings.TrimSpace(in.Reason),
		})
		return Result{Output: "memory forget staged: " + id + " (commits with episode outcome)"}, nil
	}
	write := world.MemoryWriteContextFromContext(ctx)
	write.ExpectedRevision, write.Reason = expectedRevision, strings.TrimSpace(in.Reason)
	if err := t.store.ForgetMemoryCAS(world.WithMemoryWriteContext(ctx, write), id, expectedRevision); err != nil {
		return Result{Error: "memory delete: " + err.Error()}, nil
	}
	return Result{Output: "memory forgotten: " + id}, nil
}

func (t *MemoryTool) purge(ctx context.Context, in MemoryInput) (Result, error) {
	id := strings.TrimSpace(in.MemoryID)
	reason := strings.TrimSpace(in.Reason)
	if id == "" || in.ExpectedRevision <= 0 || reason == "" {
		return Result{Error: "memory hard_purge: memory_id, expected_revision, and reason are required"}, nil
	}
	record, err := t.memoryForMutation(ctx, id)
	if err != nil {
		return Result{Error: "memory hard_purge: " + err.Error()}, nil
	}
	if record.Status == world.MemoryActive {
		return Result{Error: "memory hard_purge: active memory must be soft-forgotten first"}, nil
	}
	if record.Revision != in.ExpectedRevision {
		return Result{Error: fmt.Sprintf("memory hard_purge: memory %q changed since revision %d", id, in.ExpectedRevision)}, nil
	}
	if buffer := WorldMutationBufferFromContext(ctx); buffer != nil {
		buffer.Stage(world.Mutation{
			Op: "memory.purge", Target: id, ExpectedRevision: in.ExpectedRevision, Reason: reason,
		})
		return Result{Output: "memory hard purge staged: " + id + " (commits with episode outcome)"}, nil
	}
	write := world.MemoryWriteContextFromContext(ctx)
	write.ExpectedRevision, write.Reason = in.ExpectedRevision, reason
	if err := t.store.PurgeMemory(world.WithMemoryWriteContext(ctx, write), id, in.ExpectedRevision, reason); err != nil {
		return Result{Error: "memory hard_purge: " + err.Error()}, nil
	}
	return Result{Output: "memory permanently purged: " + id}, nil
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

func (t *MemoryTool) storageReport(ctx context.Context) (Result, error) {
	report, err := t.store.MemoryStorageReport(ctx)
	if err != nil {
		return Result{Error: "memory storage_report: " + err.Error()}, nil
	}
	body, err := json.Marshal(report)
	if err != nil {
		return Result{Error: "memory storage_report: " + err.Error()}, nil
	}
	return Result{Output: string(body)}, nil
}

type stagedMemoryProjection struct {
	records   map[string]world.MemoryRecord
	forgotten map[string]bool
}

func (t *MemoryTool) memoryForMutation(ctx context.Context, id string) (world.MemoryRecord, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return world.MemoryRecord{}, fmt.Errorf("memory_id is required")
	}
	projection := stagedMemories(ctx)
	if record, ok := projection.records[id]; ok {
		if !memoryWritable(record, world.MemoryOwnerFromContext(ctx)) {
			return world.MemoryRecord{}, fmt.Errorf("memory %q not found in current owner scope", id)
		}
		return record, nil
	}
	record, err := t.store.GetMemory(ctx, id)
	if err != nil {
		return world.MemoryRecord{}, err
	}
	if projection.forgotten[id] && record.Status == world.MemoryActive {
		record.Status = world.MemoryForgotten
		record.StorageTier = world.StorageWarm
		record.Revision++
	}
	if !memoryWritable(record, world.MemoryOwnerFromContext(ctx)) {
		return world.MemoryRecord{}, fmt.Errorf("memory %q not found in current owner scope", id)
	}
	return record, nil
}

func normalizedMemoryRelationHint(value string) (world.RelationType, error) {
	relation := world.RelationType(strings.ToLower(strings.TrimSpace(value)))
	switch relation {
	case "", world.RelationDuplicate, world.RelationSupersedes, world.RelationContradicts,
		world.RelationSupports, world.RelationCoexists, world.RelationUncertain:
		return relation, nil
	default:
		return "", fmt.Errorf("invalid relation_hint %q", value)
	}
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
				if mutation.RelationHint == world.RelationSupersedes && strings.TrimSpace(mutation.Target) != "" {
					projection.forgotten[strings.TrimSpace(mutation.Target)] = true
					delete(projection.records, strings.TrimSpace(mutation.Target))
				}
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
		case "memory.purge":
			id := strings.TrimSpace(mutation.Target)
			projection.forgotten[id] = true
			delete(projection.records, id)
		case "memory.restore":
			id := strings.TrimSpace(mutation.Target)
			var record world.MemoryRecord
			if json.Unmarshal(mutation.Body, &record) == nil && record.ID == id {
				projection.records[id] = record
				delete(projection.forgotten, id)
			}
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
			hit.Sensitivity, hit.TrustLevel = record.Sensitivity, record.TrustLevel
			hit.ConfirmationState, hit.ConflictState, hit.Revision = record.ConfirmationState, record.ConflictState, record.Revision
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
			Importance: record.Importance, Confidence: record.Confidence,
			Sensitivity: record.Sensitivity, TrustLevel: record.TrustLevel,
			ConfirmationState: record.ConfirmationState, ConflictState: record.ConflictState,
			Revision: record.Revision, Score: 1,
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

func memoryWritable(record world.MemoryRecord, owner world.MemoryOwner) bool {
	switch record.Scope {
	case world.MemoryScopeUser:
		return record.UserID != "" && record.UserID == owner.UserID
	case world.MemoryScopeSession:
		return record.SessionID != "" && record.SessionID == owner.SessionID &&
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
